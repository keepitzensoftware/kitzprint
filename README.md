# Kitz Print 1.1.0

Relais d'impression entre Dolibarr et les imprimantes du réseau. Éditeur : keepITzen. Licence : GPL v3 ou ultérieure.

Il convertit les PDF pour les imprimantes AirPrint qui ne les lisent pas, comme les Epson EcoTank. Format A4.

## Installer

1. Portainer ou Dockhand : Stacks, nouvelle stack. Container Manager : Projet, Créer.
2. Coller `compose.yaml`, avec l'adresse IP de l'imprimante.
3. Démarrer, puis ouvrir `http://adresse-du-nas:8632`.
4. Choisir un mot de passe, puis « Page de test ».

Mise à jour : récupérer la nouvelle image et recréer la stack. Les réglages restent dans le volume `kitzprint-data`.

## Réglages du YAML

| Réglage | Rôle |
|---|---|
| `KITZPRINT_PRINTER` | Adresse IP de l'imprimante, plusieurs possibles avec des virgules |
| `KITZPRINT_PORT` | Port de la page de réglages, 8632 par défaut |
| `KITZPRINT_URL` | Adresse HTTPS du reverse proxy, s'il y en a un |
| `KITZPRINT_ALLOW` | Réseau autorisé en plus du réseau local, par exemple un VPN : `100.64.0.0/10` |
| `KITZPRINT_SERVER`, `KITZPRINT_CODE`, `KITZPRINT_NAME` | Association automatique avec Dolibarr. Le code ne sert qu'une fois |

## Reverse proxy

- Destination : `http://localhost:8632` si le proxy est sur le même NAS.
- Renseigner `KITZPRINT_URL`.
- Le proxy doit transmettre l'adresse du visiteur dans `X-Forwarded-For` ou `X-Real-IP`. Sans cela, la page est refusée.
- Un visiteur hors du réseau local est refusé, même à travers le proxy.
- Pare-feu : 443 depuis le réseau local. Le port 8632 peut rester fermé.
- Rien à ouvrir sur la box : c'est le relais qui appelle Dolibarr.

## Bon à savoir

- `network_mode: host` sert à chercher les imprimantes et à les joindre directement.
- Un document n'est jamais envoyé deux fois tout seul. En cas d'échec, le bouton est à cliquer de nouveau.
- Mot de passe perdu : arrêter, supprimer `config.json` dans le volume, relancer. Un nouveau code d'association est alors nécessaire.

## Publier l'image

À chaque modification de la branche `main`, GitHub fabrique l'image Intel/AMD et ARM 64 bits et la publie sur `ghcr.io`. Il la refait tous les mois pour les correctifs d'Alpine.
Après la première publication : page du paquet, Package settings, Change visibility, Public.
