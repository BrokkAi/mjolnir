---
title: Identifiants de la GitHub App
description: Configurer des jetons d'installation de GitHub App détenus par le contrôleur pour les sessions Mjolnir et la CI.
sourceHash: "2028723da505"
---

Mjolnir peut émettre des jetons d'installation de GitHub App pour les dépôts
d'un bundle. La clé privée reste sur l'hôte contrôleur de Mjolnir, et le
contrôleur partage un jeton mis en cache entre le provisionnement, la reprise,
la synchronisation des identifiants des sessions en cours d'exécution et la
commande `mj github-token`.

## Créer et installer l'App

1. Dans GitHub, créez une GitHub App privée sous votre compte ou votre organisation.
   Consultez les guides de GitHub pour [enregistrer une App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app)
   et [choisir les permissions](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/choosing-permissions-for-a-github-app).
2. Accordez sur le dépôt **Contents: Read and write** et **Metadata: Read-only**.
   N'ajoutez **Workflows: Read and write** que si les sessions doivent faire un
   push de modifications de fichiers `.github/workflows`.
3. Installez l'App sur chaque organisation ou compte utilisateur dont Mjolnir
   doit pouvoir accéder aux dépôts. Limitez l'installation aux dépôts nécessaires.
4. Créez une clé privée pour l'App et copiez son fichier PEM sur l'hôte
   contrôleur. Réservez le fichier à l'utilisateur du démon, par exemple avec `chmod 600`.
5. Notez l'ID de l'App et, si vous le souhaitez, l'ID de chaque installation,
   depuis la page des paramètres d'installation de l'App.

## Configurer Mjolnir

Ajoutez ceci au `config.toml` du contrôleur :

```toml
[github.app]
app_id = 1234
private_key_path = "/home/mj/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

La table des installations est facultative. Lorsqu'un propriétaire en est
absent, Mjolnir demande à GitHub l'installation du dépôt ou du compte et met le
résultat en cache. Le chemin de la clé doit être lisible sur l'hôte contrôleur.
Redémarrez le démon après avoir modifié la configuration de l'App.

Les sous-ensembles de permissions sont facultatifs. Chaque table est une
attribution complète pour son type de jeton : listez chaque permission que le
jeton doit recevoir. Les noms des permissions sont les clés de permission de
GitHub, et les valeurs sont `"read"` ou `"write"`. Par exemple, les sessions
peuvent utiliser les permissions listées avec des statuts en lecture seule,
tandis que les jetons de `mj github-token` reçoivent un accès en écriture aux
statuts :

```toml
[github.app.session_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "read"
metadata = "read"

[github.app.token_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "write"
metadata = "read"
```

Ajoutez aux deux tables toute autre clé de permission requise par votre GitHub
App. Lorsqu'une table est omise, Mjolnir n'envoie pas de champ `permissions` et
GitHub applique l'attribution complète de l'installation. Mjolnir compare les
niveaux configurés à ceux de l'installation et refuse d'émettre un jeton si
l'attribution est trop restreinte. La restriction aux dépôts et les
sous-ensembles de permissions s'appliquent ensemble.

Une option facultative `[github] session_token_path = "~/.secrets/gh_agents_pat"`
remplace les jetons d'App remis aux sessions par un PAT dédié. Elle s'applique
à chaque cible au démarrage, au redémarrage, à la reprise et lors de la
synchronisation ordinaire des identifiants. Le fichier est lu sur l'hôte du
démon ; un fichier manquant ou invalide signale une erreur sans solution de
repli. Cela ne change pas les jetons d'App renvoyés par `mj github-token`.
Consultez [Configuration](/fr/configuration/#jeton-github-des-sessions-github).

Sans ce remplacement ni `[github.app]`, Mjolnir continue d'utiliser `GH_TOKEN`, `GITHUB_TOKEN` ou
`gh auth token`. La clé privée et les jetons d'installation ne sont stockés ni
dans la base de données ni dans les points de contrôle des sessions.

## Portée des jetons et limite par session

Chaque session peut utiliser les dépôts d'une seule installation de GitHub App.
La création d'une session signale une erreur lorsque son bundle nécessite plus
d'une installation. Les jetons des sessions sont limités aux dépôts de ce
bundle ; le contrôleur conserve une entrée de cache distincte pour chaque
installation et chaque ensemble trié de dépôts. Les jetons sont renouvelés
lorsqu'il leur reste moins de 10 minutes de validité. Les sessions locales,
distantes et en conteneur en cours d'exécution reçoivent le jeton renouvelé par
la synchronisation des identifiants.

Utilisez le cache partagé du démon pour obtenir un jeton destiné à la CI ou à
l'automatisation côté hôte :

```sh
export GH_TOKEN="$(mj github-token --owner acme)"
gh api /user
```

`--owner` renvoie un jeton valable pour toute l'installation. Utilisez `--repo`
pour limiter un jeton au dépôt choisi, ou répétez-la pour choisir plusieurs
dépôts de la même installation :

```sh
export GH_TOKEN="$(mj github-token --repo acme/project)"
export GH_TOKEN="$(mj github-token --repo acme/project --repo acme/tools)"
```

La commande refuse les ensembles de dépôts qui s'étendent sur plusieurs
installations.

La commande nécessite un démon en cours d'exécution et une App configurée. Sa
sortie est un identifiant : tenez-la à l'écart des journaux et jetez-la lorsque
la tâche se termine.
