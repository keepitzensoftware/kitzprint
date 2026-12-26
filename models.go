// Avis de compatibilité d'après le modèle. La preuve vient de l'imprimante elle-même, interrogée à son adresse.
package main

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
)

//go:embed models.json
var modelsJSON []byte

type rule struct {
	M, R, V, T string
	m, r       *regexp.Regexp
}

var models = func() (d struct {
	Regles   []rule
	Exemples []string
}) {
	if err := json.Unmarshal(modelsJSON, &d); err != nil {
		panic(err)
	}
	for i := range d.Regles {
		d.Regles[i].m = regexp.MustCompile("(?i)" + d.Regles[i].M)
		d.Regles[i].r = regexp.MustCompile("(?i)" + d.Regles[i].R)
	}
	return
}()

var verdicts = map[string]string{"oui": "Compatible", "probable": "Probablement compatible", "verifier": "À vérifier", "non": "Non compatible"}

func advise(name string) (string, string) {
	name = strings.TrimSpace(name)
	if regexp.MustCompile(`(?i)^(ecotank|ET-?\d)`).MatchString(name) {
		name = "Epson " + name
	}
	for _, r := range models.Regles {
		if r.m.MatchString(name) && r.r.MatchString(name) {
			return r.V, r.T
		}
	}
	return "verifier", "Modèle absent de la liste. S'il est en réseau et gère AirPrint ou Mopria, il devrait convenir."
}
