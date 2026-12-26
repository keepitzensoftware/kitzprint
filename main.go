// Kitz Print : relais d'impression entre Dolibarr et les imprimantes du réseau.
// Copyright (C) 2026 keepITzen, GPL v3 ou ultérieure.
package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"
)

const version = "1.1.1"

var pollEvery = 2 * time.Second

//go:embed page.html
var pageHTML string
var page = template.Must(template.New("p").Parse(pageHTML))

type printer struct{ ID, Name, URI string }
type config struct {
	Salt, Hash, Server, Key, Name string
	Code                          string // dernier code d'association utilisé
	Printers                      []printer
	Done                          []string
}

func (c config) printer(id string) (printer, bool) {
	for _, p := range c.Printers {
		if p.ID == id {
			return p, true
		}
	}
	return printer{}, false
}

type event struct {
	When, Title, Printer, Error string
}
type app struct {
	mu       sync.Mutex
	file     string
	c        config
	sessions map[string]time.Time
	fails    int
	failAt   time.Time
	events   []event
	linkErr  string
	linkAt   time.Time
	states   map[string]string
	found    []found
	scanned  bool
	wake     chan struct{}
	public   *url.URL // adresse du reverse proxy
	warn     string
	allow    []*net.IPNet // réseaux autorisés en plus du réseau local
}

func (a *app) get() config {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.c
	c.Printers = append([]printer(nil), a.c.Printers...)
	return c
}

// Écrit dans un fichier à côté puis le renomme : une coupure ne vide pas les réglages
func (a *app) change(f func(*config)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := a.c
	n.Printers, n.Done = append([]printer(nil), a.c.Printers...), append([]string(nil), a.c.Done...)
	f(&n)
	b, _ := json.MarshalIndent(n, "", " ")
	if err := os.WriteFile(a.file+".new", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(a.file+".new", a.file); err != nil {
		return err
	}
	a.c = n
	return nil
}
func (a *app) done(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.c.Done {
		if d == id {
			return true
		}
	}
	return false
}
func (a *app) remember(id string) error {
	return a.change(func(c *config) {
		if c.Done = append(c.Done, id); len(c.Done) > 500 {
			c.Done = c.Done[len(c.Done)-500:]
		}
	})
}
func (a *app) stateOf(id string) string { a.mu.Lock(); defer a.mu.Unlock(); return a.states[id] }
func (a *app) link(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.linkAt, a.linkErr = time.Now(), ""
	if err != nil {
		a.linkErr = err.Error()
	}
}
func (a *app) log(title, pr string, err error) {
	e := event{time.Now().Format("02/01 15:04"), title, pr, ""}
	if err != nil {
		e.Error = err.Error()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.events = append([]event{e}, a.events...); len(a.events) > 20 {
		a.events = a.events[:20]
	}
}

func token(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }
func hash(pw, salt string) string {
	k, _ := pbkdf2.Key(sha256.New, pw, []byte(salt), 300000, 32)
	return hex.EncodeToString(k)
}

func (a *app) logged(r *http.Request) bool {
	k, err := r.Cookie("kitzprint")
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.sessions[k.Value]
	return ok && time.Since(t) < 12*time.Hour
}
func (a *app) allowed(s string) bool {
	ip := net.ParseIP(strings.Trim(strings.TrimSpace(s), "[]"))
	if ip == nil {
		return false
	}
	for _, n := range a.allow {
		if n.Contains(ip) {
			return true
		}
	}
	return local(ip)
}

// Réservé au réseau local, même à travers un reverse proxy. Vide : autorisé, sinon la raison du refus.
func (a *app) visitor(r *http.Request) string {
	const no = "Réglages accessibles depuis le réseau local seulement."
	if h, _, _ := net.SplitHostPort(r.RemoteAddr); !a.allowed(h) {
		return no
	}
	real := append(strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ","), r.Header.Values("X-Real-Ip")...)
	known := false
	for _, v := range real {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if known = true; !a.allowed(v) {
			return no
		}
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	switch {
	case a.public != nil && host == strings.ToLower(a.public.Hostname()) && net.ParseIP(host) == nil:
		if !known {
			return "Le reverse proxy ne transmet pas l'adresse du visiteur : ajoutez-lui l'en-tête X-Forwarded-For."
		}
	case net.ParseIP(host) != nil, host == "localhost", !strings.Contains(host, "."), strings.HasSuffix(host, ".local"), strings.HasSuffix(host, ".lan"), strings.HasSuffix(host, ".home"), strings.HasSuffix(host, ".internal"):
	default:
		return "Adresse inconnue du relais. Pour un reverse proxy, indiquez-la dans KITZPRINT_URL."
	}
	return ""
}

func (a *app) open(w http.ResponseWriter, r *http.Request) {
	t := token(32)
	a.mu.Lock()
	for k, v := range a.sessions {
		if time.Since(v) > 12*time.Hour {
			delete(a.sessions, k)
		}
	}
	a.sessions[t] = time.Now()
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "kitzprint", Value: t, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(r.Header.Get("Origin"), "https://"), SameSite: http.SameSiteStrictMode})
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if why := a.visitor(r); why != "" {
		http.Error(w, why, 403)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != "POST" {
		a.show(w, r)
		return
	}
	// Un autre site ne peut pas piloter le relais
	if o, err := url.Parse(r.Header.Get("Origin")); err != nil || o.Host == "" || (o.Host != r.Host && (a.public == nil || o.Host != a.public.Host)) {
		http.Error(w, "Demande refusée.", 403)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 61<<20)
	if err := r.ParseMultipartForm(62 << 20); err != nil && err != http.ErrNotMultipart {
		http.Error(w, "Fichier trop gros.", 413)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	msg, bad := a.act(w, r)
	q := url.Values{}
	if msg != "" {
		q.Set("m", msg)
		if bad {
			q.Set("e", "1")
		}
	}
	http.Redirect(w, r, "/?"+q.Encode(), http.StatusSeeOther)
}

func (a *app) act(w http.ResponseWriter, r *http.Request) (string, bool) {
	do, c := r.FormValue("do"), a.get()
	pw := r.FormValue("password")
	switch {
	case do == "first" && c.Hash == "":
		if len([]rune(pw)) < 8 {
			return "Choisissez au moins 8 caractères.", true
		}
		s := token(16)
		k, taken := hash(pw, s), false
		if a.change(func(c *config) {
			if taken = c.Hash != ""; !taken {
				c.Salt, c.Hash = s, k
			}
		}) != nil {
			return "Le relais ne peut pas enregistrer ses réglages.", true
		}
		if taken {
			return "Un mot de passe existe déjà.", true
		}
		a.open(w, r)
		return "", false
	case do == "login":
		a.mu.Lock()
		block := a.fails >= 5 && time.Since(a.failAt) < time.Minute
		a.mu.Unlock()
		if block {
			return "Trop d'essais. Attendez une minute.", true
		}
		if c.Hash == "" || subtle.ConstantTimeCompare([]byte(hash(pw, c.Salt)), []byte(c.Hash)) != 1 {
			a.mu.Lock()
			a.fails, a.failAt = a.fails+1, time.Now()
			a.mu.Unlock()
			return "Mot de passe incorrect.", true
		}
		a.mu.Lock()
		a.fails = 0
		a.mu.Unlock()
		a.open(w, r)
		return "", false
	case !a.logged(r):
		return "Reconnectez-vous.", true
	}
	ctx, stop := context.WithTimeout(r.Context(), 2*time.Minute)
	defer stop()
	switch do {
	case "logout":
		if k, err := r.Cookie("kitzprint"); err == nil {
			a.mu.Lock()
			delete(a.sessions, k.Value)
			a.mu.Unlock()
		}
	case "scan":
		l := scan(ctx)
		a.mu.Lock()
		a.found, a.scanned = l, true
		a.mu.Unlock()
		if len(l) == 0 {
			return "Aucune imprimante trouvée. Ajoutez-la par son adresse IP.", true
		}
	case "add":
		host := strings.TrimSpace(r.FormValue("host"))
		if ip := net.ParseIP(host); ip == nil || ip.To4() == nil || !local(ip) {
			return "Indiquez l'adresse IP de l'imprimante, par exemple 192.168.1.50.", true
		}
		f, err := probe(ctx, host)
		if err != nil {
			return "Pas d'imprimante IPP à cette adresse. Vérifiez que l'IPP ou AirPrint est activé dans l'imprimante.", true
		}
		for _, p := range c.Printers {
			if p.URI == f.URI {
				return "Cette imprimante est déjà ajoutée.", true
			}
		}
		if err := a.change(func(c *config) { c.Printers = append(c.Printers, printer{token(6), f.Name, f.URI}) }); err != nil {
			return "Enregistrement impossible.", true
		}
		a.refresh(ctx)
		if f.Mode.Format == "" {
			return "Imprimante ajoutée, mais elle n'accepte ni le PDF ni les formats AirPrint : le relais ne pourra pas l'utiliser.", true
		}
		return "Imprimante compatible et ajoutée. Lancez une page de test.", false
	case "model":
		v, t := advise(r.FormValue("model"))
		return r.FormValue("model") + " : " + strings.ToLower(verdicts[v]) + ". " + t, v == "non"
	case "rename":
		n := strings.TrimSpace(r.FormValue("name"))
		if n == "" || len([]rune(n)) > 60 {
			return "Donnez un nom de 60 caractères au plus.", true
		}
		a.change(func(c *config) {
			for i := range c.Printers {
				if c.Printers[i].ID == r.FormValue("id") {
					c.Printers[i].Name = n
				}
			}
		})
		return "Nom enregistré.", false
	case "remove":
		a.change(func(c *config) {
			var l []printer
			for _, p := range c.Printers {
				if p.ID != r.FormValue("id") {
					l = append(l, p)
				}
			}
			c.Printers = l
		})
		return "Imprimante retirée du relais.", false
	case "test", "file":
		p, ok := c.printer(r.FormValue("id"))
		if !ok {
			return "Choisissez une imprimante.", true
		}
		doc, title := testPage(p.Name), "Page de test"
		if do == "file" {
			f, fh, err := r.FormFile("pdf")
			if err != nil {
				return "Choisissez un fichier PDF.", true
			}
			defer f.Close()
			if doc, err = io.ReadAll(f); err != nil {
				return "Fichier illisible.", true
			}
			title = fh.Filename
		}
		err := printPDF(ctx, p.URI, title, doc, options{Copies: 1})
		a.log(title, p.Name, err)
		if err != nil {
			return "Échec : " + err.Error() + ".", true
		}
		return title + " : envoyé à " + p.Name + ".", false
	case "pair":
		s, err := checkServer(r.FormValue("server"))
		if err != nil {
			return strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + ".", true
		}
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			name = "Relais"
		}
		k, err := pair(ctx, s, r.FormValue("code"), name)
		if err != nil {
			return "Association impossible : " + err.Error() + ".", true
		}
		if a.change(func(c *config) { c.Server, c.Key, c.Name, c.Code = s, k, name, "" }) != nil {
			return "Enregistrement impossible.", true
		}
		a.link(nil)
		select {
		case a.wake <- struct{}{}:
		default:
		}
		return "Relais associé à Dolibarr.", false
	case "unpair":
		a.change(func(c *config) { c.Key = "" })
		return "Relais dissocié. Supprimez aussi sa clé dans Dolibarr.", false
	}
	return "", false
}

func (a *app) refresh(ctx context.Context) {
	for _, p := range a.get().Printers {
		s := "ne répond pas"
		if u, err := url.Parse(p.URI); err == nil {
			k, stop := context.WithTimeout(ctx, 8*time.Second)
			if f, err := probe(k, u.Host); err == nil {
				if s = f.State; f.Mode.Format == "" {
					s = "non compatible"
				}
			}
			stop()
		}
		a.mu.Lock()
		a.states[p.ID] = s
		a.mu.Unlock()
	}
}

func (a *app) show(w http.ResponseWriter, r *http.Request) {
	c := a.get()
	type row struct {
		printer
		Host, State string
		OK          bool
	}
	type cand struct {
		found
		Host  string
		Known bool
		OK    bool
	}
	d := struct {
		Version, Warn, Msg, Server, Name, LinkErr, LinkAt string
		Bad, First, In, Linked, Scanned                   bool
		Printers                                          []row
		Found                                             []cand
		Events                                            []event
		Models                                            []string
	}{Version: version, Warn: a.warn, Models: models.Exemples, Msg: r.URL.Query().Get("m"), Bad: r.URL.Query().Get("e") != "", First: c.Hash == "", In: a.logged(r)}
	if d.In {
		a.mu.Lock()
		d.Server, d.Name, d.Linked, d.LinkErr, d.Scanned = c.Server, c.Name, c.Key != "", a.linkErr, a.scanned
		if !a.linkAt.IsZero() {
			d.LinkAt = a.linkAt.Format("15:04:05")
		}
		known := map[string]bool{}
		for _, p := range c.Printers {
			u, _ := url.Parse(p.URI)
			s := a.states[p.ID]
			if s == "" {
				s = "vérification…"
			}
			d.Printers = append(d.Printers, row{p, u.Host, s, strings.HasPrefix(s, "prête")})
			known[p.URI] = true
		}
		for _, f := range a.found {
			u, _ := url.Parse(f.URI)
			d.Found = append(d.Found, cand{f, u.Host, known[f.URI], f.Mode.Format != ""})
		}
		d.Events = append(d.Events, a.events...)
		a.mu.Unlock()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, d); err != nil {
		log.Print(err)
	}
}

// Petite page A4, sans outil extérieur
func testPage(name string) []byte {
	var e strings.Builder
	for _, r := range name { // police standard du PDF : lettres accentuées en octal, le reste remplacé
		switch {
		case r == '(' || r == ')' || r == '\\':
			e.WriteByte('\\')
			e.WriteRune(r)
		case r < 32 || r > 255:
			e.WriteByte('?')
		case r > 126:
			fmt.Fprintf(&e, "\\%03o", r)
		default:
			e.WriteRune(r)
		}
	}
	s := fmt.Sprintf("BT /F1 26 Tf 60 740 Td (Page de test) Tj /F1 13 Tf 0 -36 Td (Imprimante : %s) Tj 0 -22 Td (Date : %s) Tj 0 -22 Td (Kitz Print %s, keepITzen) Tj ET 0.96 0.77 0.09 rg 60 620 475 8 re f", e.String(), time.Now().Format("02/01/2006 15:04"), version)
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>", fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(s), s), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"}
	out, at := "%PDF-1.4\n", []int{}
	for i, o := range objs {
		at = append(at, len(out))
		out += fmt.Sprintf("%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := len(out)
	out += fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, n := range at {
		out += fmt.Sprintf("%010d 00000 n \n", n)
	}
	return []byte(out + fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x))
}

func main() {
	dir, port := os.Getenv("KITZPRINT_DATA"), os.Getenv("KITZPRINT_PORT")
	if dir == "" {
		dir = "data"
	}
	if port == "" {
		port = "8632"
	}
	if len(os.Args) > 1 && os.Args[1] == "health" {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 3*time.Second)
		if err != nil {
			os.Exit(1)
		}
		c.Close()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "selftest" { // vérifie que le convertisseur et ses polices sont là
		m := rasterMode{Format: "image/pwg-raster", DPI: 300, Color: true, Gray: true, Back: "normal"}
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		d, err := toRaster(ctx, testPage("Essai"), m, false, false)
		if err != nil {
			log.Fatal(err)
		}
		if len(d) < 15000 { // une page sans texte est bien plus petite
			log.Fatal("page de test vide : polices absentes")
		}
		log.Printf("conversion correcte, %d octets", len(d))
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatal(err)
	}
	a := &app{file: filepath.Join(dir, "config.json"), sessions: map[string]time.Time{}, states: map[string]string{}, wake: make(chan struct{}, 1)}
	if b, err := os.ReadFile(a.file); err == nil {
		if err := json.Unmarshal(b, &a.c); err != nil {
			log.Fatal("réglages illisibles : ", err)
		}
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	}
	if v := strings.Trim(os.Getenv("KITZPRINT_URL"), " \t\"'"); v != "" {
		if !strings.Contains(v, "://") {
			v = "https://" + v
		}
		if u, err := url.Parse(v); err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			a.warn = "KITZPRINT_URL est mal écrite et ignorée. Exemple attendu : https://impression.exemple.fr"
			log.Print(a.warn)
		} else {
			a.public = u
		}
	}
	for _, v := range strings.FieldsFunc(os.Getenv("KITZPRINT_ALLOW"), func(r rune) bool { return r == ',' || r == ' ' }) {
		_, n, err := net.ParseCIDR(v)
		if err != nil {
			log.Fatal("KITZPRINT_ALLOW : réseau attendu, par exemple 10.8.0.0/24")
		}
		a.allow = append(a.allow, n)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go a.loop(ctx)
	go a.fromYAML(ctx)
	go func() {
		for {
			a.refresh(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
	}()
	s := &http.Server{Addr: ":" + port, Handler: a, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		k, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		s.Shutdown(k)
	}()
	log.Printf("Kitz Print %s, réglages sur le port %s", version, port)
	if err := s.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
