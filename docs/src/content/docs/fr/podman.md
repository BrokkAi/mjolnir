---
title: "Podman pour Mjolnir"
description: "Installation de Podman sans root, postconditions de vérification et corrections pour les cibles conteneur de Mjolnir."
sourceHash: "49c9b93b066c"
---

Voici le contrat d'exploitation d'un hôte qui exécute les cibles Podman de Mjolnir.
Pour confier le travail à un agent de code, exécutez `mj doctor instructions --platform
linux` et `mj doctor --json`, puis donnez à l'agent de code la page d'instructions
ainsi que la sortie de `mj doctor --json`. L'hôte n'est prêt
que lorsque toutes les postconditions de la section Vérification ci-dessous sont remplies : pour
le même utilisateur non privilégié qui exécutera le conteneur sous Linux ou WSL2.

Mjolnir prend en charge Podman sans root en **version 4.0.0 ou plus récente**. Podman 4 est le minimum,
car Mjolnir s'appuie sur le comportement des espaces de noms utilisateur sans root et sur les interfaces
de la CLI qu'il sonde (`podman info`). Podman 3.x n'est pas un environnement d'exécution
pris en charge par Mjolnir.

## Plateformes

Mjolnir exécute Podman sans root sur des hôtes Linux, y compris WSL2 et des hôtes Linux distants
atteints via SSH, et sous Windows natif au moyen d'une machine Podman (consultez Windows natif
ci-dessous). Utilisez un environnement d'exécution Podman sur une machine SSH pour exécuter directement son
moteur ([SSH et SSH Podman](/fr/ssh/)). Sous macOS, utilisez Docker ou Apple
container.

Les nouveaux conteneurs de session s'exécutent avec l'uid et le gid `0:0` dans la correspondance
sans root par défaut de Podman. L'uid 0 du conteneur correspond au compte qui exécute Mjolnir : les fichiers écrits
dans les montages liés de l'hôte appartiennent donc à ce compte. Mjolnir définit `HOME=/home/hel` lors de la
création de ces conteneurs, ce qui correspond au répertoire personnel configuré de l'image de référence.
Les identifiants et les profils des harness restent préparés sous
`/var/lib/hel/profiles/<session>`. Mjolnir ne remappe pas les couches de l'image et n'en change pas le propriétaire.
Le shell de connexion root de Claude peut résoudre `HOME=/root` à partir de l'entrée passwd de root.
Le provisionnement stocke les paramètres Git hérités dans `/home/hel/.gitconfig`. Le
fichier `GIT_CONFIG_GLOBAL` global à la session du worker inclut ce chemin de manière absolue :
Git voit donc les paramètres dans les deux contextes de shell, quel que soit HOME. Mjolnir
stocke le chemin d'inclusion avec les paramètres de lancement du worker, afin qu'il soit appliqué
de nouveau lorsqu'un worker redémarre, reprend ou est mis à niveau.

Les conteneurs arrêtés créés par d'anciennes versions conservent leur espace de noms utilisateur
d'origine, l'utilisateur configuré de leur image et leur HOME. Mjolnir n'ajoute pas `--user` aux commandes
`podman exec` normales, afin que Podman utilise l'utilisateur enregistré du conteneur lors de leur
reprise. Leurs paramètres Git hérités restent dans la configuration Git globale de l'utilisateur
configuré. La configuration de leur worker inclut `/home/hel/.gitconfig` par chemin absolu :
le shell de connexion root de Claude peut donc toujours lire ces paramètres. Seuls les nouveaux conteneurs
utilisent l'identité root de la correspondance par défaut.

## Windows natif

Sous Windows natif, Podman exécute les conteneurs dans une machine virtuelle,
appelée machine Podman, qui s'appuie sur WSL2. La cible `podman` intégrée
fonctionne avec elle. Vous n'avez besoin ni d'une machine SSH ni d'une
distribution Linux à vous.

1. Installez [Podman Desktop](https://podman-desktop.io/) ou Podman pour Windows.
2. Créez et démarrez une machine, dans Podman Desktop ou avec `podman machine init`
   et `podman machine start`.
3. Exécutez `mj doctor`, puis `mj doctor --smoke`. La seconde commande télécharge
   l'image de session dans la machine et exécute un conteneur de test.

Mjolnir utilise la connexion sans root de la machine, par exemple
`podman-machine-default`, même lorsque la machine a été créée en mode rootful et que sa
connexion par défaut est `podman-machine-default-root`. Il définit
`CONTAINER_CONNECTION` sur les commandes Podman qu'il exécute et ne modifie aucun de
vos paramètres Podman. Pour utiliser une autre machine, définissez `CONTAINER_CONNECTION` sur
la connexion sans root de cette machine. Laissez `CONTAINER_HOST` non défini : Mjolnir
refuse un moteur qu'il ne peut pas rattacher à une machine Podman de cet ordinateur.

Un répertoire que vous attachez à une session est partagé avec la machine et monté
en copie sur écriture : les modifications faites dans le conteneur n'atteignent donc pas
le dossier Windows. Le cache de clones Git (décrit plus bas) est conservé sous Windows,
dans `.cache\mjolnir\git` de votre profil utilisateur.

## Comment Mjolnir utilise Podman

Pour une cible comme :

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
```

Mjolnir appelle la CLI `podman` sous l'utilisateur qui exécute Mjolnir ; il n'utilise ni
`sudo` ni un socket Podman partagé. Avant chaque session Podman et pendant que
`mj doctor` évalue Podman, Mjolnir effectue ces vérifications rapides de l'environnement d'exécution :

```console
podman --version
podman info --format json
```

La seconde vérification lit `host.security.rootless` et `host.idMappings.uidmap`.
Mjolnir refuse un moteur qui signale `serviceIsRemote`, car la cible
enregistrerait des conteneurs sur un autre hôte. La vérification préalable SSH s'assure qu'il s'agit de Linux
avant d'exécuter les commandes Podman.

Pour une session, Mjolnir démarre un conteneur détaché et étiqueté à partir de l'image
configurée, utilise `podman exec` pour le worker, Git, le harness et les commandes de clonage, et
monte un volume nommé dédié sur `/workspace/<session id>` ainsi qu'un volume temporaire
privé distinct, adossé au disque, sur `/tmp`. Le répertoire parent `/workspace`
reste sur la couche overlay inscriptible du conteneur ; les anciennes sessions dont
l'espace de travail enregistré est `/workspace` conservent cet emplacement de montage. `/tmp` a le mode
1777 et son contenu est exclu des points de contrôle. Chaque session reçoit un volume
différent : des builds simultanés ne partagent donc jamais un répertoire cible Cargo. À l'arrêt,
Mjolnir prend et vérifie d'abord le point de contrôle, arrête exactement ce conteneur, et
marque la session comme arrêtée. Il supprime ensuite le conteneur, les volumes de l'espace de travail et temporaire, et
le snapshot du cache Git, dans une opération d'arrière-plan supervisée. Une suppression lente du stockage
ne maintient donc pas la session logiquement en cours d'exécution, et l'étape de nettoyage en cours
reste visible. Aucun service supplémentaire sur l'hôte ni aucun outil auxiliaire privilégié n'est nécessaire
pour ce comportement par défaut.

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
Les bacs à sable Nitro (`kind = "nitro"`) sont pris en charge : le disque racine du bac à sable est
remplacé sur place par un clone de la nouvelle image, ses volumes d'espace de travail et `/tmp`
sont conservés, et l'ancien disque racine reste sur l'hôte jusqu'à ce que le nouveau worker
soit prêt. Il n'existe pas de repli destructeur.

Prévisualisez et mettez en file d'attente via la CLI :

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

`workspace_storage` peut remplacer cette politique sur une cible Podman :

```toml
# Default; this line can be omitted.
workspace_storage = { kind = "podman-volume" }

# Legacy workspace behavior: keep the workspace in the container writable layer.
workspace_storage = { kind = "container-layer" }
```

Le mode couche du conteneur existe pour la compatibilité ; `/tmp` reçoit toujours un stockage
temporaire natif. Il fait supprimer par `podman rm`
toute l'arborescence de l'espace de travail et peut donc rendre le nettoyage lent après de gros
builds.

### Stockage d'espace de travail facultatif géré par l'hôte

Les hôtes capables de supprimer rapidement des jeux de données de manière native peuvent adopter un petit protocole d'outil auxiliaire.
Par exemple, le script du dépôt
[`mj-zfs-workspace-helper.sh`](https://github.com/BrokkAi/mjolnir/blob/master/examples/mj-zfs-workspace-helper.sh) crée
un jeu de données ZFS enfant par session. Copiez-le vers un chemin de l'hôte appartenant à root, modifiez ses
racines fixes de jeu de données et de montage, et accordez à l'utilisateur Podman un sudo sans mot de passe pour
cette seule commande auxiliaire. Configurez ensuite la cible avec la racine de montage
et l'argv de l'outil auxiliaire :

```toml
workspace_storage = { kind = "host-helper", root = "/mnt/nvme/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-zfs-workspace-helper"] }
```

Mjolnir appelle `HELPER create RESOURCE`, `HELPER status RESOURCE` et
`HELPER destroy RESOURCE`. L'exemple valide le nom de ressource déterministe
et confine toutes les opérations sous des racines fixes ; c'est un exemple et non
un composant installé. Le répertoire créé par l'outil auxiliaire est monté comme
espace de travail complet de la session, à son chemin enregistré, et non comme un cache Cargo partagé.
Le stockage temporaire reste un volume distinct géré par Podman et ne nécessite
aucune modification de l'outil auxiliaire.

La valeur par défaut `pull_policy = "auto"` démarre une session à partir de l'image que l'hôte
possède déjà, et ne télécharge que lorsque l'hôte n'en a aucune copie. Au lieu de télécharger
pendant un lancement, le démon exécute `podman pull` pour chaque image `:latest` distante
une fois par heure, puis `podman image prune -f`, ce qui garde à jour les tags mobiles en cache
et supprime les couches orphelines. Le premier lancement attend tout de même si l'image n'a pas
été téléchargée. Les tags versionnés et
locaux restent en cache, et une image épinglée par digest n'est jamais remplacée. Définissez `pull_policy`
sur `always`, `newer`, `missing` ou `never` pour remplacer cette déduction ; `always`
et `newer` téléchargent aussi pendant le lancement. La politique `newer` de Podman conserve une
image en cache lorsque son registre est temporairement indisponible.
`mj doctor --smoke` crée en outre un conteneur jetable à partir de l'image configurée, y exécute `true`,
puis le supprime. Les sondes rapides de l'environnement d'exécution ne téléchargent jamais
d'image elles-mêmes ; un téléchargement a lieu lors de l'actualisation en arrière-plan du démon, ou pendant
le provisionnement lorsque l'hôte n'a aucune copie de l'image ou que la cible définit une
politique `always` ou `newer` explicite.

### Cache de clones Git

Pour les bundles adossés à GitHub, Mjolnir conserve des miroirs d'objets bare sous
`~/.cache/mjolnir/git/mirrors` sur l'hôte Podman. Un lancement actualise le miroir,
crée un snapshot local propre à la session sous `~/.cache/mjolnir/git/sessions`,
et ne monte que ce snapshot, en lecture seule, dans le conteneur. Le clone normal
l'utilise ensuite comme référence d'objets Git, ce qui évite de télécharger les objets à répétition
tout en préservant le comportement de la copie de travail de l'image. Les fichiers d'objets Git sont
immuables : les snapshots locaux peuvent donc les partager par liens physiques ; ni les reflinks
du système de fichiers ni des autorisations ZFS ne sont nécessaires.

Les lancements simultanés partagent une actualisation de miroir qui se chevauche. Chaque lancement épingle son
propre snapshot local avant de libérer le verrou du miroir, puis construit indépendamment tout
bundle à historique limité et définit les autorisations du snapshot. Un bundle
lent ne bloque pas les autres lancements, et l'éviction du cache ne peut pas supprimer d'objets
d'un snapshot déjà en préparation.

Le cache est opportuniste. L'absence de Git sur l'hôte, un problème d'authentification ou un
échec de préparation du cache produit un avis de lancement et se rabat sur le
clone ordinaire dans le conteneur. Un premier défaut de cache télécharge tout de même le miroir
complet ; les lancements suivants ne récupèrent que les mises à jour. Mjolnir supprime les snapshots de session après
le conteneur qui les détient et élague les miroirs inutilisés depuis 30 jours, puis applique un
plafond souple LRU de 20 Gio. Les répertoires du cache sont privés pour l'utilisateur
Podman, car ils peuvent conserver des objets provenant de dépôts privés. Vous pouvez
supprimer `~/.cache/mjolnir/git/mirrors` tant qu'aucun lancement ne le met à jour ; ne supprimez pas
le répertoire `sessions` pendant que des conteneurs gérés sont en cours d'exécution.

`mj doctor --json` n'exécute ces deux vérifications que lorsqu'un environnement d'exécution Podman local
existe, puis vérifie `podman image exists` pour chaque image configurée. `mj doctor --json --smoke` remplace ce contrôle de présence
par le test jetable complet run/exec/remove : il automatise donc
les sections 3 et 4 de Vérification pour chaque image configurée.

Un environnement d'exécution Podman sur une machine SSH reçoit les mêmes sondes et le même test de fumée, chacun
encapsulé dans un appel `ssh` non interactif vers l'hôte configuré. Chaque
correction ci-dessous s'applique alors sur cet hôte distant, sous l'utilisateur avec lequel SSH se
connecte. Les sondes s'exécutent dans `mj doctor` et lorsque vous testez la
cible dans le volet Cibles du tableau de bord. Avant chaque session sur une machine SSH,
Mjolnir vérifie seulement que l'hôte répond via SSH et suppose que Podman y est
toujours dans l'état constaté par ces vérifications : relancez donc `mj doctor` après avoir modifié Podman sur
cet hôte.

Un tel environnement d'exécution reçoit aussi une seconde vérification, `Host limits for target
<id>`, pour les limites de l'hôte qui provoquent des échecs lorsque de nombreuses sessions démarrent
en même temps. Elle indique combien de clés du noyau l'utilisateur de connexion SSH détient par rapport à son
quota dans `/proc/key-users`, car chaque conteneur prend un trousseau de clés de session
et `podman run` échoue avec `crun: create keyring` une fois le quota épuisé ; corrigez
cela sur l'hôte en augmentant `kernel.keys.maxkeys` et `kernel.keys.maxbytes`
avec sysctl. Elle indique aussi `fs.inotify.max_user_instances`, qui plafonne les
instances inotify que l'unique utilisateur de connexion peut détenir pour l'ensemble des conteneurs sans root
à la fois ; en dessous de la valeur de flotte de mj, 8192 (la valeur par défaut d'Ubuntu est 128), elle émet un avertissement,
car les observateurs de fichiers échouent alors avec `Too many open files`. Augmentez les deux avec
sysctl ; les hôtes créés par mj reçoivent `/etc/sysctl.d/90-mj-limits.conf` de
`mj ec2 create` ou `mj ec2 tune`. Elle indique aussi la valeur `MaxStartups` définie dans
`/etc/ssh/sshd_config` ou dans un fichier de configuration complémentaire lisible, qui plafonne le nombre de
connexions non authentifiées que sshd accepte simultanément ; augmentez-la à cet endroit et rechargez
sshd si le provisionnement constate des connexions interrompues. Doctor lit les fichiers plutôt
que d'exécuter `sshd -T`, qui exige les droits root : il indique donc lorsqu'un fichier complémentaire était
illisible au lieu de deviner la valeur par défaut de sshd.

Les cibles de session utilisent par défaut `ghcr.io/brokkai/mjolnir/session-base:latest`,
l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04, avec Node.js et les
harness d'agent épinglés préinstallés. Utilisez
`mj image build` pour construire une image par bundle à partir de la recette mise du projet.

Pour le mode démon en conteneur, Mjolnir publie `ghcr.io/brokkai/mjolnir/daemon`
pour `linux/amd64` et `linux/arm64`. La branche master publie `:latest` et chaque
version publie son propre tag de version. Pour construire à partir d'une copie de travail, exécutez :

```console
scripts/build-daemon-image.sh podman
```

Définissez `[daemon] image` sur `localhost/mjolnir/daemon:dev` pour utiliser la version construite localement.

## Installer Podman en mode sans root

Exécutez toutes les commandes `podman` ci-dessous sous l'utilisateur Mjolnir normal. Ne les préfixez pas par
`sudo`.

### Debian et Ubuntu

Sous Debian 12 ou Ubuntu 22.04 et versions ultérieures, installez Podman et les binaires auxiliaires
du mode sans root avec :

```console
sudo apt update
sudo apt install -y podman uidmap slirp4netns ca-certificates
```

Les versions plus anciennes des distributions peuvent fournir Podman 3.x. La commande de vérification
ci-dessous fait foi : si elle indique une version inférieure à 4.0.0, passez à une version de Debian/Ubuntu
actuellement prise en charge ou installez un paquet Podman 4+ pris en charge par la distribution
avant d'utiliser Mjolnir.

### Fedora

Installez Podman et les paquets qui fournissent les correspondances et le réseau sans root :

```console
sudo dnf install -y podman shadow-utils slirp4netns ca-certificates
```

### Attribuer des plages d'UID et de GID subordonnés

Les conteneurs sans root ont besoin d'une plage subordonnée pour l'utilisateur Mjolnir dans **les deux** fichiers
`/etc/subuid` et `/etc/subgid`. Examinez d'abord les entrées actuelles :

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
```

Si l'une des commandes n'affiche rien, un administrateur doit attribuer une plage inutilisée.
Sur une nouvelle machine où `100000-165535` n'est pas déjà attribuée, cette commande
crée une plage de 65 536 ID pour l'utilisateur courant :

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
```

Ne réutilisez pas cette plage d'exemple lorsqu'elle appartient à un autre compte ; choisissez une
autre plage sans chevauchement, conformément à la politique de comptes de l'hôte. Fermez complètement la
session de connexion et reconnectez-vous après avoir modifié l'un ou l'autre fichier. Exécutez ensuite :

```console
podman system migrate
```

## Vérification

Chaque commande ci-dessous est une postcondition. Résolvez tout échec avant d'exécuter Mjolnir.
Exécutez-les à la main pour diagnostiquer un hôte ; `mj doctor --json --smoke` vérifie
les sections 1 à 4 pour chaque cible configurée et signale les mêmes échecs
avec une correction exacte.

### 1. Podman est installé et pris en charge

```console
podman --version
```

Résultat attendu : la version indiquée est 4.0.0 ou plus récente. Par exemple,
`podman version 5.4.2` et `podman version 4.0.3` passent ; `3.x` échoue. Mettez à niveau
Podman comme décrit ci-dessus.

### 2. Le mode sans root et les correspondances subordonnées fonctionnent

Sous Linux et WSL2 :

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman info --format json
```

Résultat attendu :

- `podman info` indique `"rootless": true` sous `host.security`.
- Les entrées `host.idMappings.uidmap` font correspondre l'ID de conteneur `0` et au moins un
  ID supplémentaire (normalement une première entrée pour l'ID `0` suivie d'une entrée
  commençant à l'ID `1` avec une grande plage). Par exemple :

  ```json
  [
    { "container_id": 0, "host_id": 1000, "size": 1 },
    { "container_id": 1, "host_id": 100000, "size": 65536 }
  ]
  ```

- Sous Linux et WSL2, les deux commandes `grep` affichent une entrée pour l'utilisateur courant.

Mjolnir exécute lui-même `podman info` avant chaque session Podman locale. Il vérifie
les deux mêmes points, ce qui repère une connexion ou une machine sans plage subordonnée
utilisable. Si `podman info` signale le mode root ou ne peut pas se connecter, consultez
« Podman signale le mode root ou ne peut pas se connecter » sous « Échecs courants et
corrections exactes » ci-dessous.

### 3. L'image d'exécution configurée est disponible

Définissez `IMAGE` sur l'image utilisée par la cible. L'exemple utilise l'image par défaut :

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
podman pull "$IMAGE"
podman image exists "$IMAGE"
```

Les deux commandes doivent se terminer avec le code zéro. Pour une image construite localement, utilisez
`podman image exists "$IMAGE"` pour la vérifier.

### 4. Un conteneur peut s'exécuter, exécuter une commande et être supprimé

Définissez `IMAGE` sur l'image de la cible configurée. Les commandes ci-dessous fonctionnent telles
qu'écrites avec l'image de session par défaut :

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
CHECK_NAME="mj-podman-check-$$"
podman run --init --detach --name "$CHECK_NAME" "$IMAGE" sleep infinity
podman exec "$CHECK_NAME" /bin/sh -c 'printf "Mjolnir Podman exec works\n"'
podman rm --force "$CHECK_NAME"
```

Résultat attendu : chaque commande se termine avec le code zéro, la commande `exec` affiche `Mjolnir Podman exec
works`, et `podman container exists "$CHECK_NAME"` se termine avec un code non nul après la
commande de suppression.

### 5. Les conteneurs peuvent joindre GitHub en HTTPS

Cette vérification indépendante utilise une petite image contenant curl : elle ne suppose donc pas que curl
est présent dans chaque image d'exécution personnalisée :

```console
podman run --rm docker.io/curlimages/curl:8.10.1 \
  -fsSIL --max-time 15 https://github.com/ -o /dev/null
```

Résultat attendu : code de sortie zéro. Cela confirme le DNS, le réseau des conteneurs sans root,
les certificats d'AC et l'accès HTTPS sortant nécessaires pour cloner les bundles GitHub.

## Échecs courants et corrections exactes

### `newuidmap` ou `newgidmap` est absent

Vérifiez les outils auxiliaires :

```console
command -v newuidmap
command -v newgidmap
```

Si l'une des commandes échoue, installez le paquet qui les fournit, puis ouvrez une
nouvelle session de connexion et relancez la vérification :

```console
sudo apt install -y uidmap
# or, on Fedora:
sudo dnf install -y shadow-utils
```

### Aucune entrée `/etc/subuid` ou `/etc/subgid` après la création de l'utilisateur

Créez des plages sans chevauchement pour l'utilisateur Mjolnir, puis déconnectez-vous et reconnectez-vous :

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman system migrate
```

Si la plage d'exemple est déjà attribuée, l'administrateur doit plutôt choisir une
plage inutilisée. Ne modifiez pas les correspondances d'un autre compte.

### Podman signale le mode root ou ne peut pas se connecter

`podman info` indique `"rootless": false` lorsque Podman s'exécute en root.
Mjolnir exige un moteur sans root.

Sous Linux et WSL2, exécutez Mjolnir sous l'utilisateur ordinaire, sans `sudo`. Si une connexion
distante est sélectionnée, désactivez-la et vérifiez le moteur local :

```console
unset CONTAINER_HOST CONTAINER_CONNECTION
podman info --format json
```

Mjolnir refuse un moteur `serviceIsRemote` sous Linux, car la cible locale
enregistrerait des conteneurs sur un autre hôte. Utilisez plutôt une cible Podman `ssh` pour une
autre machine.

### Les téléchargements ou le HTTPS vers GitHub échouent dans un conteneur

Distinguez d'abord un problème DNS/TLS de l'hôte d'un problème de réseau des conteneurs avec la commande HTTPS
ci-dessus. Installez `ca-certificates` et `slirp4netns` avec les commandes de la distribution s'ils
sont absents. Les proxys d'entreprise doivent être configurés pour l'environnement Podman sans root
et transmis aux conteneurs conformément à la politique de l'organisation ;
ne placez jamais d'identifiants de proxy dans la configuration commitée de Mjolnir.

### WSL2

Utilisez une distribution **WSL2** à jour, pas WSL1. Sous Windows, vérifiez la version
et mettez à jour le noyau WSL lorsque Podman signale `operation not permitted` ou que les espaces de noms
utilisateur ne sont pas disponibles :

```powershell
wsl -l -v
wsl --update
wsl --shutdown
```

Rouvrez ensuite la distribution Linux, installez Podman et `uidmap` dans cette
distribution, configurez-y `/etc/subuid` et `/etc/subgid`, et relancez chaque
commande de vérification. Mjolnir utilise directement la CLI Podman et ne nécessite ni
socket d'API Podman ni service systemd, mais le réseau sans root exige toujours
la prise en charge du noyau WSL2 et `slirp4netns` (ou la configuration `pasta` de la distribution).
Gardez les dépôts de Mjolnir et le stockage de Podman dans le système de fichiers Linux (par exemple
sous `~/`), pas dans `/mnt/c`, pour obtenir des autorisations Linux correctes et des performances
nettement meilleures du système de fichiers overlay.
