# Actions en un clic : ce que le module Dolibarr doit fournir au relais Kitz Print

À coller dans la conversation du module « Actions en un clic », avec le ZIP de One Click Downloader.

## Demande

- Module Dolibarr 23 et 24, tout dans `custom`, qui regroupe des petites actions indépendantes en un clic.
- Actions au départ : téléchargement en ZIP (repris de One Click Downloader) et impression en un clic. D'autres viendront.
- Impression : bouton sur la fiche et sur les lignes des listes, pour les devis et les factures (à confirmer).
- L'imprimante est mémorisée pour chaque PC, dans le navigateur, avec une imprimante par défaut par utilisateur.
- Sans relais : le bouton ouvre la fenêtre d'impression du navigateur avec le PDF prêt.
- Réglages exportables et importables, sans les clés des relais.

## Écran « Imprimantes » des réglages : le YAML prêt à coller

L'utilisateur remplit : modèle de l'imprimante, son adresse IP, nom du relais, port (8632), adresse du reverse proxy (facultative). L'image est `ghcr.io/keepitzensoftware/kitzprint:1`.

- Le modèle donne un avis de compatibilité, avec les règles de `models.json` (dépôt Kitz Print) : compatible, probablement compatible, à vérifier, non compatible.
- L'avis n'est qu'indicatif : l'état réel, renvoyé par le relais dans `poll`, le remplace dès l'association.
- Un `state` qui commence par « prête » veut dire que l'imprimante peut imprimer, même suivi d'un avertissement : « prête (un bac est vide) ». Tout autre texte est un problème à afficher.
- Le bouton « Créer le YAML » crée un code d'association valable 60 minutes, le temps d'installer, et affiche le YAML avec un bouton « Copier ».
- Le YAML est celui de `compose.yaml` (dépôt Kitz Print), avec `KITZPRINT_PRINTER`, `KITZPRINT_PORT`, `KITZPRINT_URL`, `KITZPRINT_SERVER`, `KITZPRINT_CODE` et `KITZPRINT_NAME` remplis.
- Les valeurs saisies sont contrôlées avant d'entrer dans le YAML : IP locale, port, adresse, nom sans guillemet ni retour à la ligne.
- L'écran indique ensuite « En attente du relais », puis « Associé ».

## Échanges avec le relais, protocole 1

Une seule adresse, par exemple `https://mon-dolibarr/custom/lemodule/relay.php`, sans connexion Dolibarr. Toujours en POST avec du JSON.
En-têtes : `X-Kitz-Protocol: 1`, `X-Kitz-Action`, `X-Kitz-Key` (sauf pour `pair`).

| Action | Reçu | Réponse |
|---|---|---|
| `pair` | `{code, name, version}` | `{"key": "..."}`, 32 à 200 caractères |
| `poll` | `{printers: [{id, name, state}], version}` | `{"jobs": [{id, printer, title, copies, duplex, mono, sha256}]}` |
| `file` | `{id}` | le PDF, 60 Mo au plus |
| `result` | `{id, state: "ok" ou "error", message}` | `{}` |

- Clé absente, inconnue ou supprimée, ou code faux : réponse 401 ou 403. Pas de redirection : le relais ne les suit pas.
- `poll` arrive toutes les 2 secondes : réponse légère, sans charger tout Dolibarr.

## Sécurité

- Code d'association : usage unique, 10 minutes à la main et 60 minutes dans un YAML, essais limités.
- Clé : tirée au hasard, gardée hachée dans Dolibarr, supprimable depuis les réglages.
- `file` ne donne que les documents demandés pour ce relais, jamais un chemin de fichier.
- La demande d'impression vérifie les droits de l'utilisateur sur le document et le jeton anti-falsification.
- Un travail est donné une seule fois. Non pris au bout de 5 minutes : abandonné, avec un message à l'utilisateur.
