// Réglages venus du YAML : imprimantes et association avec Dolibarr, sans passer par la page.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

func (a *app) fromYAML(ctx context.Context) {
	go a.yamlPrinters(ctx)
	server, code, name := os.Getenv("KITZPRINT_SERVER"), strings.ToUpper(strings.TrimSpace(os.Getenv("KITZPRINT_CODE"))), strings.TrimSpace(os.Getenv("KITZPRINT_NAME"))
	if server == "" || code == "" {
		return
	}
	s, err := checkServer(server)
	if err != nil {
		log.Print("KITZPRINT_SERVER : ", err)
		return
	}
	if name == "" {
		name = "Relais"
	}
	for wait := 5 * time.Second; ; wait = min(2*wait, time.Minute) {
		if a.get().Code == code { // un code ne sert qu'une fois, même après un redémarrage
			return
		}
		k, err := pair(ctx, s, code, name)
		if err == nil || errors.Is(err, errKey) {
			e := a.change(func(c *config) {
				if c.Code = code; err == nil {
					c.Server, c.Key, c.Name = s, k, name
				}
			})
			if err != nil {
				log.Print("Code d'association refusé : créez-en un nouveau dans Dolibarr")
				a.log("Association avec Dolibarr", "", errors.New("code refusé ou expiré"))
			} else if e == nil {
				log.Print("Relais associé à Dolibarr")
			} else {
				log.Print("Réglages impossibles à écrire : ", e)
			}
			return
		}
		log.Print("Association : ", err, ", nouvel essai")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Une imprimante éteinte au démarrage est ajoutée dès qu'elle répond
func (a *app) yamlPrinters(ctx context.Context) {
	for _, h := range strings.FieldsFunc(os.Getenv("KITZPRINT_PRINTER"), func(r rune) bool { return r == ',' || r == ' ' }) {
		ip := net.ParseIP(h)
		if ip == nil || ip.To4() == nil || !local(ip) {
			log.Print("KITZPRINT_PRINTER : adresse IP locale attendue, reçu ", h)
			continue
		}
		go func() {
			for {
				for _, p := range a.get().Printers {
					if u, err := url.Parse(p.URI); err == nil && u.Hostname() == h {
						return
					}
				}
				k, stop := context.WithTimeout(ctx, 20*time.Second)
				f, err := probe(k, h)
				stop()
				if err == nil {
					if a.change(func(c *config) { c.Printers = append(c.Printers, printer{token(6), f.Name, f.URI}) }) == nil {
						log.Print("Imprimante ajoutée : ", f.Name)
						a.refresh(ctx)
					}
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		}()
	}
}
