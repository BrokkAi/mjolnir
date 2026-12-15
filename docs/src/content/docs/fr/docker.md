---
title: "Docker pour Mjolnir"
description: "Configuration de Docker, répertoires attachés avec OverlayFS, cycle de vie et vérification pour les cibles conteneur de Mjolnir."
sourceHash: "09324e29ece5"
---

Voici le contrat d'exploitation des hôtes qui exécutent les cibles Docker de Mjolnir.
Mjolnir pilote la CLI Docker et exige qu'elle atteigne un démon Docker Linux.
Pour Docker sur cette machine, les répertoires sources attachés doivent être visibles dans le
système de fichiers du démon Docker. Sous Linux avec un démon natif, les répertoires attachés en copie
sur écriture utilisent OverlayFS, et le stockage inscriptible se trouve dans des volumes
gérés par Docker. Sous macOS, chaque démon Docker (Docker Desktop, Colima, OrbStack) s'exécute
dans une VM Linux qui atteint les répertoires de l'hôte par un partage de fichiers, comme le fait aussi Docker
Desktop sous Linux. Un partage de fichiers ne peut pas servir de base à un overlay : sur ces
démons, les répertoires attachés en copie sur écriture sont donc montés en lecture seule, et Mjolnir signale chacun d'eux
au démarrage de la session. Le répertoire doit tout de même être partagé avec la VM. Pour Docker sur une machine SSH, les sources attachées
se trouvent sur l'hôte SSH configuré. Le contrôleur utilise la CLI Docker et n'installe pas
Docker en local pour une cible SSH.

## Configurer une cible

```toml
[targets.docker]
kind = "docker"
```

Une cible Docker SSH utilise la configuration OpenSSH existante et exécute les opérations Docker
sur le système de fichiers de l'hôte distant :

```toml
[machines.builder]
kind = "ssh"
host = "builder"

[targets.builder-docker]
kind = "docker"
machine = "builder"
```

La valeur `host` est une destination SSH (généralement un alias de
`~/.ssh/config`). Elle doit permettre un `ssh builder true` non interactif ; configurez
les clés et la vérification de l'hôte avant d'exécuter `mj doctor`. L'utilisateur distant doit
pouvoir exécuter Docker, et Docker Engine doit y être installé et en cours d'exécution.
Mjolnir ne transfère pas de socket Docker, ne crée pas de contexte Docker et n'installe pas
Docker sur la machine du contrôleur.

Avant le lancement, Mjolnir exécute :

```console
docker info --format '{{json .}}'
```

La commande doit réussir et indiquer `linux` comme système d'exploitation du serveur.
Lorsque Docker sans root signale qu'il ne peut pas appliquer une limite de CPU ou de mémoire demandée,
Mjolnir abandonne cette limite et indique comment configurer la délégation des cgroups.
Pour chaque session, Mjolnir démarre un conteneur détaché et étiqueté, utilise `docker exec`
et `docker cp` pour le worker et ses fichiers, et ne supprime exactement ce conteneur
qu'une fois le point de contrôle réussi.

Chaque session monte aussi un volume Docker privé adossé au disque sur `/tmp`, avec
le mode 1777 afin que les utilisateurs non root de l'image puissent créer des fichiers temporaires. Les écritures temporaires
vont directement dans le système de fichiers de l'hôte du démon plutôt que dans la couche
inscriptible du conteneur. Ce volume est exclu des points de contrôle et supprimé après
le conteneur : son contenu est donc perdu lorsque l'environnement de la session est détruit. Un
répertoire explicitement attaché sur `/tmp` conserve son comportement configuré.

Les mises à niveau du démon se reconnectent aux workers compatibles et laissent en place les conteneurs existants,
le stockage de l'espace de travail, les fichiers temporaires et les caches de compilation. **Redémarrer l'agent**
redémarre le worker et le harness dans le même conteneur, en préservant son
système de fichiers même lorsque l'image ou les paramètres du conteneur configurés ont changé.
Les nouvelles sessions utilisent l'image configurée.

Choisissez **Mettre à niveau le conteneur et redémarrer…** dans le menu de la session, ou l'option
de mise à niveau de la boîte de dialogue Redémarrer, pour remplacer explicitement un conteneur. La
confirmation affiche l'image actuelle et l'image cible. Les montages indépendants existants de l'espace
de travail et du cache sont rattachés ; ils ne sont jamais reconstruits à partir d'un
point de contrôle. L'état de la couche inscriptible du conteneur, y compris les paquets installés
manuellement, peut être perdu. Un point de contrôle ne préserve pas tout
l'environnement. Le journal privé du worker et l'état du harness sont transférés afin que
le travail accepté et l'état de la conversation survivent.

Les mises à niveau demandées pendant un travail attendent la réservation atomique d'inactivité du worker.
La demande en attente survit au remplacement du démon et peut être annulée avant que le
remplacement ne commence. La source arrêtée est conservée jusqu'à ce que le worker de remplacement
soit prêt. Un remplacement en échec conserve son stockage et son intention de récupération durable.

L'opération prend en charge les conteneurs Podman/Docker détenus, locaux et SSH, dont
l'espace de travail se trouve sur un volume inscriptible ou un montage lié. Un espace de travail stocké uniquement dans la
couche du conteneur, des montages temporaires en copie sur écriture, des conteneurs enfants empruntés et
des paramètres de moteur non pris en charge produisent un refus de préservation avant l'arrêt du
worker. En particulier, une session Docker par défaut dont l'espace de travail se trouve dans la
couche du conteneur ne peut pas utiliser cette voie de mise à niveau. Les conteneurs Apple ne sont pas pris en charge.
Il n'existe pas de repli destructeur.

Prévisualisez et mettez en file d'attente via la CLI :

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

La valeur par défaut `pull_policy = "auto"` lance avec `docker run --pull=missing` : une
session démarre donc à partir de l'image en cache. Le démon maintient plutôt à jour les images
`:latest` distantes : une fois par heure, il exécute `docker pull` puis
`docker image prune -f` pour chacune de ces images. Les tags versionnés, les noms locaux et les
références épinglées par digest restent en cache. Docker n'a pas d'option `--pull=newer` :
Mjolnir associe donc un `newer` et un `always` explicites à `docker run --pull=always` :
Docker vérifie le digest du manifeste dans le registre et réutilise les couches inchangées.
`missing` et `never` correspondent directement aux politiques d'exécution Docker du même nom.

## Windows natif

Sous Windows natif, Docker Desktop exécute son moteur Linux dans une machine
virtuelle. La cible `docker` intégrée fonctionne avec lui, sans machine SSH ni
distribution Linux à vous.

1. Installez [Docker Desktop](https://www.docker.com/products/docker-desktop/) et
   démarrez-le en mode conteneurs Linux.
2. Exécutez `mj doctor`, puis `mj doctor --smoke`. La seconde commande exécute un
   conteneur de test et y attache un répertoire de test en lecture seule.

Docker Desktop atteint les dossiers Windows par un partage de fichiers, qui ne peut
pas servir de base à un overlay en copie sur écriture : chaque répertoire attaché est
donc monté en lecture seule (voir ci-dessous). Mjolnir exécute Docker depuis
Windows PowerShell et n'a pas besoin de `sh`.

## Répertoires attachés en écriture

Mjolnir conserve le même comportement des répertoires attachés sur Docker et Podman. Un
répertoire attaché en écriture se lit depuis le répertoire de l'hôte sélectionné, mais ses écritures vont dans des répertoires
upper et work OverlayFS appartenant à la session, ce qui laisse le répertoire d'origine de l'hôte
inchangé. Les répertoires attachés en lecture seule restent des montages liés ordinaires en lecture
seule.

Pour chaque répertoire attaché en écriture, Mjolnir crée un volume local Docker étiqueté de
cette forme :

```console
docker volume create --driver local \
  --label dev.mj.managed=true \
  --label dev.mj.session=<session-id> \
  --opt type=overlay \
  --opt device=overlay \
  --opt o=lowerdir=<source>,upperdir=<upper>,workdir=<work> \
  <volume-name>
```

Le pilote de volume local intégré de Docker transmet ces options à l'opération de montage
Linux. Les répertoires upper et work se trouvent dans un volume Docker de stockage sous-jacent distinct et étiqueté,
sur le système de fichiers Linux du démon. Un outil auxiliaire éphémère qui utilise
l'image configurée crée ces répertoires ; il ne nécessite aucun mode privilégié. La source
reste le répertoire partagé de l'hôte : Mjolnir ne la copie pas dans le volume.
Mjolnir vérifie les étiquettes de propriété avant de réutiliser ou de supprimer des ressources et
refuse les volumes ou conteneurs auxiliaires étrangers en collision. La couche inscriptible
préserve le propriétaire et les autorisations du répertoire source. Comme pour les montages
Docker ordinaires, les fichiers des répertoires attachés doivent permettre l'accès à l'utilisateur configuré de l'image ;
Mjolnir ne réécrit pas le propriétaire des fichiers et n'exécute pas la session en root.

En cas d'échec du lancement, Mjolnir ne supprime que les ressources portant l'identité de session
attendue. Lors d'une suspension ou d'une destruction, il supprime d'abord le conteneur, puis ses
volumes étiquetés, puis le volume de stockage sous-jacent. Il conserve le volume de stockage sous-jacent si
le conteneur ou un volume n'a pas pu être supprimé, ce qui évite une suppression sous un
montage actif.

OverlayFS exige un démon Linux dont les montages overlay fonctionnent. Ses répertoires upper et
work doivent se trouver sur le même système de fichiers compatible. Mjolnir fait automatiquement
passer en lecture seule les sources de répertoires attachés connues pour être incompatibles, comme NFS, SMB, FUSE, FAT
ou un autre OverlayFS, et signale ce changement pendant le lancement.

## Vérifier Docker et l'image

Les cibles de session utilisent par défaut `ghcr.io/brokkai/mjolnir/session-base:latest`,
l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04, avec Node.js et les
harness d'agent épinglés préinstallés. Utilisez
`mj image build` pour construire une image par bundle à partir de la recette mise du projet.
Le mode démon en conteneur utilise `ghcr.io/brokkai/mjolnir/daemon`.

Pour une cible locale, vérifiez que la CLI peut atteindre le démon et télécharger l'image
de la cible. Les exemples utilisent l'image de session par défaut :

```console
docker info
docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Pour une cible SSH, exécutez les vérifications équivalentes sur l'hôte configuré :

```console
ssh builder docker info
ssh builder docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Exécutez ensuite les vérifications de Mjolnir :

```console
mj doctor --json
mj doctor --json --smoke
```

La vérification ordinaire contrôle le démon et chaque image configurée. Le test de
fumée crée son répertoire source temporaire dans le répertoire personnel partagé de l'utilisateur sous
macOS, ou dans le répertoire temporaire de l'hôte sous Linux. Avec un démon Linux natif,
il attache le répertoire par la voie OverlayFS gérée, écrit au travers de
la vue du conteneur, confirme que le répertoire source n'a pas changé, puis
supprime le conteneur, le volume overlay et le volume de stockage sous-jacent. Avec un démon
hébergé dans une VM, il attache le répertoire en lecture seule, comme le font les sessions dans ce cas, et confirme
que le conteneur peut le lire mais pas y écrire. Un test de fumée en échec est
`fixable` : `mj doctor --smoke` se termine donc avec un code non nul. Les répertoires sources situés hors
des emplacements partagés de la VM doivent être partagés dans la configuration de Docker Desktop ou de
Colima avant de pouvoir être attachés. Résolvez chaque résultat `fixable` avant de lancer une session.

## Cache de clones Git et récupération

Les cibles Docker utilisent le même cache de clones Git de l'hôte que les cibles Podman locales. Pour
Docker sur une machine SSH, ce cache se trouve sur l'hôte SSH. Mjolnir monte en lecture seule un snapshot
de session, laisse le clone situé dans le conteneur emprunter ses objets, et se rabat sur un
clone réseau normal si la préparation du cache échoue. Les snapshots de session sont supprimés
après le conteneur qui les détient.

Si Mjolnir se termine alors qu'un conteneur survit, `mj recover scan` trouve les conteneurs Docker
qui portent les étiquettes de propriété de Mjolnir, y compris sur un hôte Docker
SSH. Par défaut, l'analyse n'inclut que les conteneurs marqués de l'identité `dev.mj.instance`
de l'instance Mjolnir actuelle. Utilisez `--all-instances` pour inclure
les autres instances et les conteneurs plus anciens, non marqués. L'adoption vérifie la propriété
et l'accès à l'instance, démarre un conteneur arrêté lorsque c'est sûr, et
reconnecte son worker. Un point de contrôle suivi d'une reprise normale provisionne plutôt un nouveau
conteneur Docker à partir de l'archive de récupération vérifiée, sur le même hôte.
Si l'espace de travail d'origine du worker est absent de la base de données du contrôleur,
l'adoption regroupe la session dans un espace de travail `Recovered`. Un contrôleur neuf ne peut
reconstruire la transcription que tant que le worker conserve tout son historique d'événements.
Une fois qu'un point de contrôle vérifié a permis d'élaguer les événements plus anciens, la récupération
exige aussi cette archive de point de contrôle ; conservez les données d'origine du contrôleur ou importez
son point de contrôle au lieu d'adopter la session dans une base de données vide.
