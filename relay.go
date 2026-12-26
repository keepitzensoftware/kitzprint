// Liaison avec Dolibarr : c'est toujours le relais qui appelle, aucun port n'est à ouvrir.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var web = func() *http.Client {
	return &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 90 * time.Second},
		// Une redirection ferait partir la clé ailleurs
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}()

// HTTPS obligatoire, sauf pour un Dolibarr du réseau local
func checkServer(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("adresse invalide : copiez celle affichée dans Dolibarr")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip != nil && local(ip)) {
		return "", errors.New("l'adresse doit commencer par https://")
	}
	return u.String(), nil
}

type job struct {
	ID      string `json:"id"`
	Printer string `json:"printer"`
	Title   string `json:"title"`
	Copies  int    `json:"copies"`
	Duplex  bool   `json:"duplex"`
	Mono    bool   `json:"mono"`
	Sha256  string `json:"sha256"`
}

func ask(ctx context.Context, server, key, action string, in any, limit int64) ([]byte, error) {
	b, _ := json.Marshal(in)
	r, err := http.NewRequestWithContext(ctx, "POST", server, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Kitz-Protocol", "1")
	r.Header.Set("X-Kitz-Action", action)
	r.Header.Set("User-Agent", "KitzPrint/"+version)
	if key != "" {
		r.Header.Set("X-Kitz-Key", key)
	}
	res, err := web.Do(r)
	if err != nil {
		return nil, errors.New("Dolibarr ne répond pas")
	}
	defer res.Body.Close()
	d, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	switch {
	case err != nil:
		return nil, errors.New("réponse de Dolibarr interrompue")
	case res.StatusCode == 401 || res.StatusCode == 403:
		return nil, errKey
	case res.StatusCode != 200:
		return nil, fmt.Errorf("Dolibarr répond avec le code %d", res.StatusCode)
	case int64(len(d)) > limit:
		return nil, errors.New("document trop gros")
	}
	return d, nil
}

var errKey = errors.New("liaison refusée par Dolibarr : code expiré ou clé supprimée")

func pair(ctx context.Context, server, code, name string) (string, error) {
	d, err := ask(ctx, server, "", "pair", map[string]string{"code": strings.ToUpper(strings.TrimSpace(code)), "name": name, "version": version}, 1<<16)
	if err != nil {
		return "", err
	}
	var o struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(d, &o) != nil || len(o.Key) < 32 || len(o.Key) > 200 {
		return "", errors.New("cette adresse n'est pas celle du module d'impression")
	}
	return o.Key, nil
}

func (a *app) loop(ctx context.Context) {
	wait := pollEvery
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-a.wake:
		}
		c := a.get()
		if c.Key == "" {
			wait = 2 * time.Second
			continue
		}
		err := a.poll(ctx, c)
		a.link(err)
		if err == nil {
			wait = pollEvery
		} else if wait *= 2; wait > time.Minute || errors.Is(err, errKey) {
			wait = time.Minute
		}
	}
}

func (a *app) poll(ctx context.Context, c config) error {
	type pr struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		State string `json:"state"`
	}
	l := []pr{}
	for _, p := range c.Printers {
		l = append(l, pr{p.ID, p.Name, a.stateOf(p.ID)})
	}
	d, err := ask(ctx, c.Server, c.Key, "poll", map[string]any{"printers": l, "version": version}, 1<<20)
	if err != nil {
		return err
	}
	var o struct {
		Jobs []job `json:"jobs"`
	}
	if json.Unmarshal(d, &o) != nil {
		return errors.New("réponse de Dolibarr illisible")
	}
	for _, j := range o.Jobs {
		if j.ID == "" || a.done(j.ID) {
			continue // jamais deux fois le même document
		}
		// Noté avant tout : ni une coupure ni un échec ne provoquent une impression en double
		if a.remember(j.ID) != nil {
			return errors.New("le relais ne peut pas écrire son journal")
		}
		p, ok := c.printer(j.Printer)
		var e error
		if !ok {
			e = errors.New("imprimante inconnue du relais")
		} else {
			e = a.run(ctx, c, p, j)
		}
		state, msg := "ok", ""
		if e != nil {
			state, msg = "error", e.Error()
		}
		a.log(j.Title, p.Name, e)
		for i := 0; i < 3; i++ {
			if _, err := ask(ctx, c.Server, c.Key, "result", map[string]string{"id": j.ID, "state": state, "message": msg}, 1<<16); err == nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
	return nil
}

func (a *app) run(ctx context.Context, c config, p printer, j job) error {
	ctx, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	pdf, err := ask(ctx, c.Server, c.Key, "file", map[string]string{"id": j.ID}, 60<<20)
	if err != nil {
		return err
	}
	if h := sha256.Sum256(pdf); j.Sha256 != "" && !strings.EqualFold(j.Sha256, hex.EncodeToString(h[:])) {
		return errors.New("document reçu incomplet")
	}
	return printPDF(ctx, p.URI, j.Title, pdf, options{j.Copies, j.Duplex, j.Mono})
}
