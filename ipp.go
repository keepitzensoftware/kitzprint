// Impression par IPP (le protocole « AirPrint » des imprimantes réseau). Bibliothèque standard uniquement.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type attrs map[string][]string

var ippPaths = []string{"/ipp/print", "/ipp/printer", "/ipp", "/ipp/port1", "/"}

// Les imprimantes ont un certificat fait par elles-mêmes : accepté ici, sur le réseau local seulement
var printerHTTP = &http.Client{Timeout: 90 * time.Second, Transport: &http.Transport{
	Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: false,
	DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
		h, _, _ := net.SplitHostPort(a)
		ip := net.ParseIP(h)
		if ip == nil || !local(ip) {
			return nil, errors.New("imprimante hors du réseau local")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, n, a)
	},
}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func local(ip net.IP) bool { return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() }

type tag struct {
	t    byte
	n, v string
}

func ippEncode(op uint16, uri string, oper, job []tag) []byte {
	var b bytes.Buffer
	b.Write([]byte{1, 1})
	binary.Write(&b, binary.BigEndian, op)
	binary.Write(&b, binary.BigEndian, uint32(1))
	put := func(t tag) {
		b.WriteByte(t.t)
		binary.Write(&b, binary.BigEndian, uint16(len(t.n)))
		b.WriteString(t.n)
		binary.Write(&b, binary.BigEndian, uint16(len(t.v)))
		b.WriteString(t.v)
	}
	b.WriteByte(1)
	put(tag{0x47, "attributes-charset", "utf-8"})
	put(tag{0x48, "attributes-natural-language", "fr"})
	put(tag{0x45, "printer-uri", uri})
	for _, t := range oper {
		put(t)
	}
	if len(job) > 0 {
		b.WriteByte(2)
		for _, t := range job {
			put(t)
		}
	}
	b.WriteByte(3)
	return b.Bytes()
}

func ippDecode(r io.Reader) (uint16, attrs, error) {
	d, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		return 0, nil, err
	}
	if len(d) < 9 {
		return 0, nil, errors.New("réponse vide")
	}
	status, a, i, last := binary.BigEndian.Uint16(d[2:4]), attrs{}, 8, ""
	for i < len(d) && d[i] != 3 {
		t := d[i]
		i++
		if t < 0x10 {
			continue
		}
		if i+2 > len(d) {
			break
		}
		n := int(binary.BigEndian.Uint16(d[i:]))
		i += 2
		if i+n+2 > len(d) {
			break
		}
		if n > 0 {
			last = string(d[i : i+n])
		}
		i += n
		m := int(binary.BigEndian.Uint16(d[i:]))
		i += 2
		if i+m > len(d) {
			break
		}
		v := d[i : i+m]
		i += m
		switch {
		case (t == 0x21 || t == 0x23) && m == 4:
			a[last] = append(a[last], fmt.Sprint(int32(binary.BigEndian.Uint32(v))))
		case t == 0x22 && m == 1:
			a[last] = append(a[last], fmt.Sprint(v[0] == 1))
		case t == 0x32 && m == 9: // résolution : points par pouce, ou par centimètre
			x := int32(binary.BigEndian.Uint32(v))
			if v[8] == 4 {
				x = int32(float64(x)*2.54 + 0.5)
			}
			a[last] = append(a[last], fmt.Sprintf("%ddpi", x))
		case t == 0x33 && m == 8: // plage : on garde la plus grande valeur
			a[last] = append(a[last], fmt.Sprint(int32(binary.BigEndian.Uint32(v[4:]))))
		case t >= 0x40 && t < 0x4a:
			a[last] = append(a[last], string(v))
		}
	}
	return status, a, nil
}

func ippCall(ctx context.Context, uri string, req []byte, doc []byte) (uint16, attrs, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return 0, nil, err
	}
	port, scheme := u.Port(), "http"
	if port == "" {
		port = "631"
	}
	if u.Scheme == "ipps" {
		scheme = "https"
	}
	r, err := http.NewRequestWithContext(ctx, "POST", scheme+"://"+net.JoinHostPort(u.Hostname(), port)+u.EscapedPath(), io.MultiReader(bytes.NewReader(req), bytes.NewReader(doc)))
	if err != nil {
		return 0, nil, err
	}
	r.ContentLength = int64(len(req) + len(doc))
	r.Header.Set("Content-Type", "application/ipp")
	res, err := printerHTTP.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0, nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return ippDecode(res.Body)
}

type found struct {
	URI, Name, State string
	Duplex, A4       bool
	Stopped          bool
	Copies           int
	Mode             rasterMode
}

// Interroge une adresse : quelle imprimante, et accepte-t-elle le PDF ?
func probe(ctx context.Context, host string) (*found, error) {
	var last error = errors.New("aucune réponse")
	for _, s := range []string{"ipp", "ipps"} {
		for _, p := range ippPaths {
			uri := s + "://" + host + p
			st, a, err := ippCall(ctx, uri, ippEncode(0x000B, uri, []tag{{0x44, "requested-attributes", "all"}}, nil), nil)
			if err != nil {
				last = err
				var ne net.Error
				if errors.As(err, &ne) {
					break // la machine ne répond pas sur ce protocole : inutile d'essayer les autres chemins
				}
				continue
			}
			if st >= 0x400 || len(a["document-format-supported"]) == 0 {
				last = fmt.Errorf("réponse IPP %#x", st)
				continue
			}
			f := &found{URI: uri, State: stateText(a), Stopped: stopped(a)}
			for _, k := range []string{"printer-info", "printer-make-and-model", "printer-name"} {
				if len(a[k]) > 0 && strings.TrimSpace(a[k][0]) != "" {
					f.Name = strings.TrimSpace(a[k][0])
					break
				}
			}
			if f.Name == "" {
				f.Name = host
			}
			f.Mode = chooseMode(a)
			for _, d := range a["media-supported"] {
				f.A4 = f.A4 || d == "iso_a4_210x297mm"
			}
			if len(a["copies-supported"]) > 0 {
				fmt.Sscan(a["copies-supported"][0], &f.Copies)
			}
			for _, d := range a["sides-supported"] {
				f.Duplex = f.Duplex || strings.HasPrefix(d, "two-sided")
			}
			return f, nil
		}
	}
	return nil, last
}

var reasons = []struct{ k, v string }{{"media-empty", "plus de papier"}, {"media-needed", "papier à remettre"}, {"media-jam", "bourrage papier"}, {"toner-empty", "toner vide"}, {"marker-supply-empty", "encre ou toner vide"}, {"cover-open", "capot ouvert"}, {"door-open", "capot ouvert"}, {"offline", "hors ligne"}, {"paused", "en pause"}, {"toner-low", "toner bientôt vide"}, {"marker-supply-low", "encre ou toner bientôt vide"}}

func stopped(a attrs) bool { return len(a["printer-state"]) > 0 && a["printer-state"][0] == "5" }

// L'imprimante signale aussi ce qui ne l'empêche pas d'imprimer, par exemple un bac inutilisé et vide
func minor(r string, stop bool) bool {
	if strings.HasSuffix(r, "-report") || strings.HasSuffix(r, "-warning") {
		return true
	}
	return !stop && (strings.HasPrefix(r, "media-empty") || strings.HasPrefix(r, "media-needed") || strings.HasPrefix(r, "toner-") || strings.HasPrefix(r, "marker-supply-"))
}

func stateText(a attrs) string {
	var bad, info []string
	add := func(l []string, v string) []string {
		if slices.Contains(l, v) {
			return l
		}
		return append(l, v)
	}
	for _, r := range a["printer-state-reasons"] {
		for _, k := range reasons {
			if !strings.HasPrefix(r, k.k) {
				continue
			}
			if !minor(r, stopped(a)) {
				bad = add(bad, k.v)
			} else if strings.HasPrefix(r, "media-empty") || strings.HasPrefix(r, "media-needed") {
				info = add(info, "un bac est vide")
			} else {
				info = add(info, k.v)
			}
			break
		}
	}
	switch {
	case len(bad) > 0:
		return strings.Join(bad, ", ")
	case stopped(a) && len(info) > 0:
		return "arrêtée (" + strings.Join(info, ", ") + ")"
	case stopped(a):
		return "arrêtée"
	case len(info) > 0:
		return "prête (" + strings.Join(info, ", ") + ")"
	}
	return "prête"
}

type options struct {
	Copies int
	Duplex bool
	Mono   bool
}

// Envoie un PDF et attend la réponse de l'imprimante
func printPDF(ctx context.Context, uri, title string, pdf []byte, o options) error {
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return errors.New("le fichier reçu n'est pas un PDF")
	}
	if o.Copies < 1 || o.Copies > 50 {
		o.Copies = 1
	}
	if r := []rune(title); len(r) > 80 {
		title = string(r[:80])
	}
	u, err := url.Parse(uri)
	if err != nil {
		return err
	}
	f, err := probe(ctx, u.Host)
	if err != nil {
		return fmt.Errorf("l'imprimante ne répond pas (%v)", err)
	}
	if f.Mode.Format == "" {
		return errors.New("cette imprimante n'accepte ni le PDF ni les formats AirPrint")
	}
	duplex := o.Duplex && f.Duplex
	doc, times := pdf, 1
	if f.Mode.Format != "application/pdf" {
		if doc, err = toRaster(ctx, pdf, f.Mode, o.Mono, duplex); err != nil {
			return err
		}
	}
	if o.Copies > 1 && f.Copies < o.Copies { // l'imprimante ne sait pas compter : on envoie plusieurs fois
		times, o.Copies = o.Copies, 1
	}
	for i := 0; i < times; i++ {
		if err := send(ctx, f, title, doc, o, duplex); err != nil {
			if i > 0 {
				return fmt.Errorf("%d exemplaire(s) sur %d : %w", i, times, err)
			}
			return err
		}
	}
	return nil
}

func send(ctx context.Context, f *found, title string, doc []byte, o options, duplex bool) error {
	oper := []tag{{0x42, "requesting-user-name", "Kitz Print"}, {0x42, "job-name", title}, {0x49, "document-format", f.Mode.Format}}
	var c [4]byte
	binary.BigEndian.PutUint32(c[:], uint32(o.Copies))
	var job []tag
	if o.Copies > 1 {
		job = append(job, tag{0x21, "copies", string(c[:])})
	}
	if f.A4 {
		job = append(job, tag{0x44, "media", "iso_a4_210x297mm"})
	}
	if f.Duplex {
		s := "one-sided"
		if duplex {
			s = "two-sided-long-edge"
		}
		job = append(job, tag{0x44, "sides", s})
	}
	if o.Mono {
		job = append(job, tag{0x44, "print-color-mode", "monochrome"})
	}
	st, a, err := ippCall(ctx, f.URI, ippEncode(0x0002, f.URI, oper, job), doc)
	if err != nil {
		return fmt.Errorf("envoi interrompu, vérifiez si le document est sorti avant de recommencer (%v)", err)
	}
	if st >= 0x400 {
		return fmt.Errorf("refusé par l'imprimante (code IPP %#x)", st)
	}
	if len(a["job-id"]) == 0 {
		return nil
	}
	var id int32
	fmt.Sscan(a["job-id"][0], &id)
	binary.BigEndian.PutUint32(c[:], uint32(id))
	held := false
	for i := 0; i < 20; i++ {
		select {
		case <-ctx.Done():
			return nil // document accepté : on ne le redonne pas
		case <-time.After(1500 * time.Millisecond):
		}
		st, a, err = ippCall(ctx, f.URI, ippEncode(0x0009, f.URI, []tag{{0x21, "job-id", string(c[:])}}, nil), nil)
		if err != nil || st >= 0x400 || len(a["job-state"]) == 0 {
			return nil
		}
		switch a["job-state"][0] {
		case "9":
			return nil
		case "7", "8":
			return errors.New("impression annulée par l'imprimante")
		}
		held = a["job-state"][0] == "6"
	}
	// Encore en cours après 30 s : un échec seulement si l'imprimante est arrêtée, pas pour un simple avertissement
	u, _ := url.Parse(f.URI)
	if p, err := probe(ctx, u.Host); err == nil && (p.Stopped || held) {
		if strings.HasPrefix(p.State, "prête") {
			p.State = "l'imprimante l'a mis en attente"
		}
		return errors.New("document reçu mais pas encore sorti, regardez l'imprimante avant de recommencer : " + p.State)
	}
	return nil
}

// Cherche les imprimantes du réseau : chaque adresse voisine du NAS, port 631
func scan(ctx context.Context) []found {
	hosts := map[string]bool{}
	ifs, _ := net.Interfaces()
	for _, f := range ifs {
		if f.Flags&net.FlagUp == 0 || f.Flags&net.FlagLoopback != 0 || strings.HasPrefix(f.Name, "docker") || strings.HasPrefix(f.Name, "br-") || strings.HasPrefix(f.Name, "veth") {
			continue
		}
		as, _ := f.Addrs()
		for _, x := range as {
			n, ok := x.(*net.IPNet)
			if !ok || n.IP.To4() == nil || !n.IP.IsPrivate() {
				continue
			}
			ip := n.IP.To4()
			for i := 1; i < 255; i++ {
				hosts[fmt.Sprintf("%d.%d.%d.%d", ip[0], ip[1], ip[2], i)] = true
			}
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var out []found
	gate := make(chan struct{}, 64)
	for h := range hosts {
		wg.Add(1)
		go func(h string) {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			c, err := (&net.Dialer{Timeout: 700 * time.Millisecond}).DialContext(ctx, "tcp", h+":631")
			if err != nil {
				return
			}
			c.Close()
			k, stop := context.WithTimeout(ctx, 8*time.Second)
			defer stop()
			if f, err := probe(k, h); err == nil {
				mu.Lock()
				out = append(out, *f)
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
