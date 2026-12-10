---
title: Exécuter le démon dans un conteneur
description: Exécuter le démon Mjolnir comme une instance Docker ou Podman autonome avec son propre volume de données.
sourceHash: "74097b8d8089"
---

Par défaut, Mjolnir exécute son démon sur l'hôte. Définir `[daemon] runtime` sur
`docker` ou `podman` est une option à activer explicitement qui déplace tout le
démon dans un seul conteneur de longue durée.

Le conteneur est une machine à part entière. Il dispose d'un réseau et d'un
espace de noms de PID privés, de son propre système de fichiers et d'un volume
de données nommé, monté sur `/var/lib/mjolnir`. Il ne monte ni votre répertoire
personnel, ni les copies de travail de vos projets, ni les répertoires de
données de l'hôte, sauf si vous les demandez dans `[daemon] mounts`. Tout ce
qui appartient à Mjolnir — la base de données des sessions, la configuration,
les répertoires personnels des harness, les caches, les points de contrôle et
l'index de l'historique — se trouve dans ce volume.

## L'activer

```toml
[daemon]
runtime = "docker"          # or "podman"; "host" is the default
# image = "ghcr.io/brokkai/mjolnir/daemon:latest" # optional override
# mounts = ["/srv/projects"]  # optional host directories
```

Exécutez ensuite n'importe quelle commande :

```console
mj sessions
```

Le premier démarrage télécharge `ghcr.io/brokkai/mjolnir/daemon`, crée le volume
nommé et le conteneur, puis démarre `mj daemon-run` à l'intérieur. Les versions
publiées utilisent l'étiquette de leur version et les builds de développement
utilisent `:latest`. Les démarrages suivants réutilisent le même conteneur et le
même volume. `mj daemon status` indique le nom du conteneur.

Cette image par défaut est distincte de `ghcr.io/brokkai/mjolnir/session-base:latest`,
l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04, avec Node.js
et les harness d'agent épinglés préinstallés. Changer l'image d'une cible de
session ne change pas l'image du démon.

L'image contient le démon et le worker de session. Les sessions qui ciblent
`localhost` exécutent leur worker à l'intérieur du conteneur du démon. Mjolnir
prépare à la demande les harness épinglés et Node.js pour les sessions, la
découverte des modèles, `mj login` et les vérifications de quota. Les
installations de harness et les connexions persistent dans le volume.

L'image est construite à partir de `containers/Containerfile.daemon`. Pour la
construire depuis une copie de travail Git, exécutez
`scripts/build-daemon-image.sh podman` (ou passez `docker`) et définissez
`[daemon] image` sur `localhost/mjolnir/daemon:dev`.

## Données et redémarrages

Le volume est la partie durable. Arrêter le démon, remplacer son build ou le
redémarrer ne fait perdre ni le stockage ni la configuration. Supprimer le
conteneur tant que son volume subsiste est également sans danger ; le démarrage
suivant crée un nouveau conteneur et monte le même volume.

`mj daemon stop` demande au démon de s'arrêter. S'il ne répond pas, Mjolnir
arrête le conteneur par l'intermédiaire du moteur. Un arrêt forcé arrête aussi
les workers qui s'exécutent dans ce conteneur.

## Configuration et connexions

Démarrez `mj` sur un volume neuf et attendez que la boîte de dialogue d'accueil
ait fini de découvrir les agents. La configuration du premier lancement prépare
les harness dans le conteneur du démon et configure le volume. Utilisez
`mj login` pour vous connecter.

```console
mj login --profile codex
```

Lorsque le placement en conteneur est activé, `mj login` et les vérifications
de prérequis de `mj doctor` s'exécutent à l'intérieur du conteneur du démon,
avec les répertoires personnel, de données et de configuration pointant vers
le volume.

## Répertoires de l'hôte

Par défaut, le conteneur n'a accès à aucun fichier de l'hôte. Pour permettre à
une session de modifier un répertoire de l'hôte, nommez-le explicitement :

```toml
[daemon]
runtime = "docker"
mounts = ["/srv/projects"]
```

Le répertoire apparaît au même chemin absolu à l'intérieur du conteneur. C'est
un montage lié ordinaire : les modifications que fait l'agent sont des
modifications de l'hôte. Rien d'autre de l'hôte n'est visible.

## Revenir à l'hôte

`host` et `docker`/`podman` sont des placements différents, avec des
répertoires de données différents. Revenir à l'hôte n'est pas nécessaire pour
un usage normal. Si vous le faites, considérez le volume comme la source de
vérité et copiez ou exportez ce dont vous avez besoin avant de démarrer un
démon sur l'hôte ; les deux stockages ne sont pas fusionnés automatiquement.

## Prérequis

- Docker avec un démon Linux joignable, y compris Docker Desktop sous macOS ou
  Windows.
- Ou Podman sans privilèges root sous Linux.
- Le moteur de conteneurs doit pouvoir télécharger depuis `ghcr.io`.
