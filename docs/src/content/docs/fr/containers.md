---
title: Cibles conteneur
description: Configurer une cible conteneur jetable pour Mjolnir et démarrer votre première session isolée.
sourceHash: "665e81e745a0"
---

## Ce qu'apportent les cibles conteneur

Chaque session sur une cible conteneur s'exécute dans son propre conteneur
jetable et étiqueté, avec l'un de ces environnements d'exécution : Podman sous
Linux, WSL2 ou Windows natif avec une machine Podman, Docker avec un démon Linux
joignable (y compris une VM sous macOS ou Docker Desktop sous Windows natif), ou
l'environnement d'exécution `container` d'Apple sous macOS 26 ou une
version plus récente sur Apple silicon. Ces environnements d'exécution peuvent
fonctionner sur l'hôte contrôleur ou sur un hôte pris en charge via SSH.
L'isolation par conteneur choisit toujours la politique d'exécution
`unconstrained` de Mjolnir. Le paramètre `permissions` n'est disponible que pour
un environnement d'exécution bare sur une machine SSH. Mjolnir traduit la
politique dans le contrôle propre au harness choisi : `agent-full-access` pour
Codex, `bypassPermissions` pour Claude Code, `auto` pour Kimi Code, l'option de
lancement `--always-approve` de Grok Build, le paramètre de configuration
`"permission": "allow"` d'OpenCode ou le `permission_mode` `allow` de DSH.
Muse prépare `:ask-me`, choisit les approbations `allowAll`, désactive la
relecture automatique de muse-acp et ne désactive que le bac à sable
(`--disable-sandbox`) : il s'exécute donc sans vérification des autorisations,
comme OpenCode. L'adaptateur `muse-native` choisit son mode `allowAll` et démarre
`muse acp` avec `--disable-sandbox`. Le contrôle de chacun des autres harness approuve chaque appel. Notez que
le mode de Kimi Code s'appelle `auto`, mais qu'il ne s'agit pas d'une politique
de gardien qui n'approuve que les appels à faible risque.

Les sessions bare sur localhost conservent les approbations configurées. Codex,
Claude Code, Grok Build, Muse Code et Antigravity proposent des modes gardien.
Kimi Code, OpenCode et DSH n'en ont pas : ils demandent avant d'utiliser des
outils (OpenCode via un hook que Mjolnir ajoute, DSH avant chaque écriture,
commande et appel d'outil MCP) et exécutent chaque commande directement sur
l'hôte sans bac à sable ; le [gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir)
répond donc à ces demandes.

Le contenu du dépôt d'une session en conteneur provient toujours d'un clone
réseau. Une session locale qui exécute l'agent dans un répertoire de cette
machine peut tout de même être déplacée ou reprise dans un conteneur : Mjolnir
reprend un snapshot de cette copie de travail, le conteneur clone le dépôt
distant réseau de la copie de travail elle-même, et le snapshot restaure
par-dessus le clone, dans `/workspace/<session id>/<directory name>`, les
commits sans push de la copie de travail ainsi que ses modifications indexées et
non indexées des fichiers suivis. Chaque session obtient son propre répertoire sous
`/workspace`, de sorte que deux sessions sur un même hôte ne travaillent jamais
au même chemin ; les sessions dont le conteneur a été créé avant cette version
conservent le `/workspace` partagé. Les fichiers non suivis, ceux que Git ignore et tout ce qui
se trouve hors de la copie de travail ne sont pas transférés, et une copie de
travail sans dépôt distant réseau ne peut pas devenir un espace de travail de
conteneur. Consultez
[Reprendre une session locale dans un conteneur](/fr/sessions/#reprendre-une-session-locale-dans-un-conteneur).

Suspendre une session écrit et vérifie d'abord une archive de récupération, puis
supprime exactement ce conteneur. Aucun espace de travail de session modifiable
ne persiste au-delà de la session, à l'exception de ce que l'archive de
récupération a capturé et de ce dont vous avez fait un push vers un dépôt
distant. Mjolnir peut conserver des objets Git en lecture seule dans le cache de
clones de l'hôte décrit ci-dessous.

Les sessions Podman et Docker, locales ou via SSH, montent sur `/tmp` un volume
privé distinct, stocké sur disque. Les fichiers temporaires utilisent
directement le système de fichiers de l'hôte au lieu de la couche inscriptible
du conteneur, sans consommer d'allocation mémoire tmpfs. Le répertoire a les
permissions `1777` habituelles et fonctionne avec des utilisateurs d'image non
root. Un répertoire explicitement attaché sur `/tmp` conserve son comportement
configuré.

Les fichiers temporaires sont exclus des points de contrôle. Suspendre ou
détruire la session supprime son conteneur et son volume temporaire. Les mises à
niveau du démon, l'action Redémarrer l'agent ordinaire et les mises à niveau de
conteneur qui préservent le stockage conservent le stockage et les fichiers
temporaires existants. Les conteneurs plus anciens conservent leur disposition
de montages d'origine ; Redémarrer ne crée jamais silencieusement un nouveau
conteneur pour changer cette disposition.

Pour les sessions Podman qui utilisent un volume d'espace de travail ou un
stockage d'espace de travail géré par l'hôte, le montage couvre
`/workspace/<session id>` ; le répertoire parent `/workspace` lui-même reste sur
la couche inscriptible du conteneur. Les sessions anciennes dont l'espace de
travail enregistré est `/workspace` conservent cet emplacement de montage.
Gardez les résultats durables dans les répertoires des dépôts du projet : les
fichiers arbitraires situés ailleurs sur le volume de l'espace de travail ne
sont pas inclus dans les points de contrôle.

## Prérequis

Installez chaque environnement d'exécution que vous voulez utiliser comme cible :

- **Podman sans root 4.0 ou plus récent** sous Linux ou WSL2. Consultez
  [Podman pour Mjolnir](/fr/podman/) pour les étapes d'installation et de vérification.
- **Une machine Podman** sous Windows natif, par exemple depuis Podman Desktop. Consultez
  [Windows natif](/fr/podman/#windows-natif).
- **Docker avec un démon Linux joignable**, y compris Colima sous macOS et
  Docker Desktop sous Windows natif. Consultez [Docker pour Mjolnir](/fr/docker/)
  pour son contrat OverlayFS et de cycle de vie, ainsi que
  [Windows natif](/fr/docker/#windows-natif).
- **La CLI `container` d'Apple** sous macOS 26 ou plus récent sur Apple silicon.

Les versions du contrôleur pour Linux exigent glibc 2.28 ou une version plus
récente. Les workers de session sont des binaires musl statiques distincts : les
deux architectures Linux sont fournies à côté de `mj` sous le nom
`mj-worker-<arch>-unknown-linux-musl`. Le contrôleur choisit et téléverse le
worker correspondant au conteneur ou à l'hôte distant. Les paquets macOS
incluent aussi un `mj-worker` natif pour les sessions bare locales.

## Images de session

L'image de session par défaut est `ghcr.io/brokkai/mjolnir/session-base:latest`,
l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04, avec Node.js
et les harness d'agent épinglés préinstallés. Mjolnir installe dans la session
le worker correspondant.
Après le clonage, **Installer les outils du projet** demande à mise ce que
déclarent les fichiers de recette et de version du dépôt, comme `mise.toml`,
`rust-toolchain.toml` et `.nvmrc`, et qui manque à l'image. Le harness démarre
immédiatement et les outils manquants s'installent en arrière-plan ; l'agent est
informé du début et de la fin de l'installation. Un échec de l'installation des
outils produit un avis visible avec le chemin du journal.

Déclarez les dépendances dans [Environnements de projet](/fr/project-environments/).
Pour éviter de les installer dans chaque nouveau conteneur, utilisez
`mj image build` pour publier une image de projet et `mj image status` pour
vérifier son affectation. Les images de projet remplacent l'image de la cible
pour leur plateforme. Vous pouvez aussi définir directement l'`image` d'une
cible ; consultez [Images personnalisées](/fr/custom-images/).

Les conteneurs Podman locaux et SSH reçoivent `--cap-add=PERFMON`. Le profilage
avec Podman sans root exige aussi que le paramètre `kernel.perf_event_paranoid`
de l'hôte soit réglé à 1 ou moins, ainsi qu'un profil seccomp qui autorise
`perf_event_open` avec `CAP_PERFMON`. Installez les outils de profilage dans la
recette du projet si nécessaire.

## L'image du démon

Mjolnir publie `ghcr.io/brokkai/mjolnir/daemon` pour `linux/amd64` et
`linux/arm64` pour le [mode démon en conteneur](/fr/daemon-container/). Les
versions publiées utilisent un tag de version immuable et les builds de
développement utilisent `:latest`. L'image contient Mjolnir et son worker.
Mjolnir installe les harness à la demande.

Les vérifications de quota s'exécutent à côté du démon et ne démarrent jamais de
conteneur. Codex, Grok et Claude Code utilisent une CLI installée dans le `PATH`
de l'hôte ; Grok trouve aussi la copie présente dans le répertoire `bin` de son
profil. Si la CLI est absente, Mjolnir prépare la même installation gérée et
épinglée que celle qu'utilisent les workers bare. Si la préparation échoue ou si
la plateforme n'est pas prise en charge, le rapport de quota explique pourquoi
le harness est indisponible. Les vérifications de quota ne provoquent pas le
téléchargement de l'image de la version publiée.

Les anciennes valeurs de `[quota] runtime` (`auto`, `host`, `podman` et
`docker`) sont acceptées mais ignorées, et supprimées lors de l'enregistrement
de la configuration. Lorsque le démon s'exécute dans un conteneur, il prépare et
exécute les vérifications de quota dans ce conteneur. Sous macOS, Claude Code
lit sa connexion dans le trousseau (Keychain) de l'hôte.

L'image du démon contient le worker de session correspondant dans
`/opt/mjolnir/mj-worker` et enregistre son identité de build dans l'étiquette
`org.brokk.mjolnir.worker-build`. Pour les images de session qui ont besoin
qu'un worker soit installé, Mjolnir copie le binaire correspondant qui se trouve
à côté de `mj`.

## Mettre à niveau les sessions

La mise à niveau de `mj` se reconnecte aux workers existants compatibles et
préserve leurs conteneurs. Les mises à niveau prises en charge qui ne
concernent que le worker ont lieu dans le conteneur existant, sous la
réservation atomique d'inactivité du worker. Les nouvelles sessions utilisent la
nouvelle image par défaut ; les sessions existantes conservent leur image
jusqu'à une opération explicite de l'utilisateur. Une mise à niveau explicite du
conteneur utilise l'image résolue de la cible et installe les outils de son
projet une fois la copie de travail rattachée.
**Redémarrer l'agent** conserve toujours le conteneur actuel et son système de fichiers.

**Mettre à niveau le conteneur et redémarrer…** est disponible dans le menu de
la session et comme alternative dans la boîte de dialogue Redémarrer lorsqu'une
image configurée plus récente est disponible. Examinez l'image actuelle et
l'image cible avant d'accepter. La mise à niveau rattache les mêmes montages
d'espace de travail, temporaire et de cache de compilation. Elle transfère
séparément le journal privé du worker et l'état du harness, sans reconstruire
l'espace de travail à partir d'un point de contrôle. Les fichiers de la couche
inscriptible du conteneur, y compris les paquets installés manuellement, peuvent
être perdus ; un point de contrôle ne préserve pas l'environnement entier.

Les workers occupés terminent d'abord le travail accepté. Les mises à niveau en
attente survivent au remplacement du démon, ne retardent pas la passation du
démon et peuvent être annulées avant le début du remplacement. Une mise à niveau
échouée conserve son stockage et son intention de récupération. Les conteneurs
Podman/Docker locaux et SSH dont Mjolnir est propriétaire, avec des espaces de
travail inscriptibles montés indépendamment, sont pris en charge. Les espaces de
travail limités à la couche (y compris les espaces de travail Docker par
défaut), les montages transitoires en copie sur écriture, les conteneurs enfants
empruntés, les conteneurs Apple et les surcharges de moteur non prises en charge
produisent une erreur de préservation avant l'arrêt du worker.

Utilisez `mj upgrade-container --session <id>` pour afficher un aperçu, ajoutez
`--acknowledge-writable-layer-loss` pour mettre la demande en file d'attente, ou
utilisez `--cancel` pour annuler une demande en attente. L'[API HTTP](/fr/api-reference/#mises-à-niveau-des-conteneurs)
expose la même sémantique d'aperçu, d'acquittement et d'annulation.

## Choisir un environnement d'exécution dans l'interface

Créez une session et choisissez un environnement d'exécution local dans le
sélecteur de cible. Mjolnir vérifie sa disponibilité en arrière-plan et bloque
les choix indisponibles. Démarrez un service arrêté, puis appuyez sur
**prefix+shift+r** pour revérifier.

Utilisez **prefix+s Paramètres → Environnements d'exécution** pour remplacer
l'image de conteneur, les ressources par défaut ou l'environnement, ou pour
ajouter une connexion SSH ou EC2.

Une image simple comme `ubuntu:24.04` fonctionne toujours si vous la saisissez
ici : Mjolnir installe Git et GitHub CLI via le gestionnaire de paquets de
l'image et télécharge lui-même Node et les artefacts des harness la première
fois qu'une session en a besoin. Ce travail s'exécute dans chaque nouveau
conteneur, ce qui ralentit le démarrage de la session. Une image de projet
préconstruite évite de répéter l'installation des outils du projet.

Les cibles conteneur utilisent par défaut `pull_policy = "auto"`. Avec cette
valeur par défaut, les lancements Podman et Docker n'attendent pas de registre :
ils démarrent à partir de l'image que l'hôte possède déjà et ne la téléchargent
que lorsque l'hôte n'en a aucune copie.

Quelques secondes après le démarrage du démon Mjolnir, celui-ci télécharge
chaque image de conteneur configurée que l'hôte ne possède pas, afin que votre
première session n'attende pas le registre. Podman local, Docker local, Podman
via SSH, Docker via SSH, Apple container et Apple container sur une machine SSH
y participent tous. Le tableau de bord affiche « Downloading image ... » pendant
un téléchargement et « Image ... is ready » lorsqu'il se termine. Si vous créez
une session alors que son image est encore en cours de téléchargement, la
session affiche une étape « Pull image » et attend ce téléchargement au lieu
d'en démarrer un second.

Le démon actualise aussi les images distantes `:latest` éligibles une fois par
heure et supprime les images orphelines que laisse chaque téléchargement. Les
tags versionnés et les références par digest sont téléchargés une
fois s'ils sont absents, puis seulement vérifiés, car leur contenu ne peut pas
changer. Une image `localhost/...` ne peut pas du tout être téléchargée ; si
elle est absente, le démon le signale une seule fois plutôt que toutes les
heures.

Définissez `pull_policy` à côté de `image` sur `always`, `newer`, `missing` ou
`never` lorsqu'une cible a besoin d'une politique explicite. Sur Podman et
Docker, `always` ou `newer` télécharge l'image pendant le lancement et
l'actualise toutes les heures en arrière-plan. Apple évalue la politique pendant
le provisionnement. Seul `never` exclut entièrement une image du téléchargement
au démarrage. Les conteneurs existants en cours d'exécution ne sont jamais
remplacés sur place.

## Cache de clones Git

Podman local, Docker local, Podman via SSH, Docker via SSH, Apple container et
Apple container sur une machine SSH mettent tous en cache les objets des dépôts
GitHub sous `~/.cache/mjolnir/git` de l'utilisateur de l'hôte des conteneurs.
Avant le lancement, Mjolnir actualise un miroir bare et crée un snapshot de
session isolé dont les objets immuables sont partagés au moyen de liens
physiques ordinaires du système de fichiers. Le snapshot est monté en lecture
seule et le clone ordinaire dans le conteneur emprunte ses objets, de sorte que
le choix de la branche, les filtres d'extraction (checkout) et le comportement
de Git propre à l'image restent inchangés.

Il s'agit d'une optimisation et non d'un prérequis. Si Git sur l'hôte, les
identifiants ou le clonage local par liens physiques sont indisponibles, Mjolnir
signale l'absence dans le cache et utilise le clone réseau ordinaire. Le premier
lancement remplit tout de même le miroir complet. Mjolnir supprime les
snapshots de session après leur conteneur, supprime les miroirs inutilisés
depuis 30 jours et applique un plafond souple de 20 GiB en évinçant les éléments
les moins récemment utilisés. Le cache peut contenir des objets de dépôts privés
et est créé avec des permissions réservées à l'utilisateur. Vous pouvez
supprimer `~/.cache/mjolnir/git/mirrors` tant qu'aucun lancement ne le met à
jour ; ne supprimez pas le répertoire `sessions` pendant que des conteneurs
gérés s'exécutent.

## Vérifier avec `mj doctor`

```console
mj doctor --json
```

Cette commande affiche un tableau lisible par machine de vérifications de
prérequis. Résolvez chaque vérification signalée comme `fixable` — chacune
indique ce qui ne va pas et comment le corriger — puis exécutez à nouveau
`mj doctor --json`. Recommencez jusqu'à ce qu'il n'en reste aucune. L'ensemble
des vérifications qu'exécute Mjolnir continue de s'étoffer : considérez donc
l'état `fixable` comme faisant autorité plutôt que de chercher des noms de
vérification précis.

Une fois toutes les vérifications réussies, exécutez la même commande avec
`--smoke` pour un test de bout en bout : il crée et supprime un conteneur
jetable, ce qui confirme que tout le parcours fonctionne au-delà des
vérifications statiques des prérequis. Pour Docker, il vérifie aussi
un répertoire temporaire attaché. Il vérifie la copie sur écriture et le
nettoyage des volumes sur Docker Linux natif, et l'accès en lecture seule sur
Docker adossé à une VM.

```console
mj doctor --json --smoke
```

## Première session

```console
mj
```

Cette commande ouvre l'interface du terminal de Mjolnir. Appuyez sur **Créer** ou
**prefix+c** depuis n'importe où pour ouvrir l'assistant complet de nouvelle session.
Il vous guide dans le choix d'un profil, d'une cible et d'un bundle.

Avant le lancement, vous pouvez dimensionner l'allocation de CPU et de mémoire
du conteneur. L'assistant part de l'allocation mémorisée pour cet hôte physique,
ou de 4 CPU et 8 GiB lorsqu'aucune allocation n'a été mémorisée. La plus petite
allocation acceptée est de 2 CPU et 4 GiB. Cochez **Enregistrer comme
dimensionnement par défaut** pour mémoriser la taille choisie pour cet hôte
physique ; laissez la case décochée pour conserver la valeur par défaut
précédente :

| Touche | Effet |
| --- | --- |
| `+` | Double l'allocation actuelle |
| `-` | Divise l'allocation actuelle par deux |
| `c` | Ajoute 8 CPU |
| `m` | Ajoute 50 % de mémoire |
| `r` | Rétablit la base de 4 CPU / 8 GiB |

Mjolnir indique aussi la quantité de CPU et de RAM qui reste après prise en
compte de chaque conteneur actif sur l'hôte physique et d'une réserve pour le
système d'exploitation de l'hôte. Une surallocation du CPU produit un
avertissement et le lancement se poursuit. Docker et Podman autorisent aussi la
surallocation de la RAM avec un avertissement, y compris sur un Mac : leurs
limites sont des plafonds, et non de la mémoire réservée par des conteneurs
inactifs. Seules les cibles `container` d'Apple refusent la surallocation de la
RAM, car leurs VM ne rendent pas la mémoire libérée à macOS. La création, la
reprise et le déplacement appliquent la même politique. Mjolnir n'arrête pas de
sessions automatiquement.

L'assistant se termine sur un écran de récapitulatif où vous pouvez ajouter,
modifier ou retirer des répertoires attachés avant le lancement. Chaque
répertoire attaché a un mode d'accès :

| Mode | Effet |
| --- | --- |
| `ro` (par défaut) | Le conteneur peut lire le répertoire, mais pas le modifier. |
| `cow` | Le conteneur écrit dans une surcouche privée en copie sur écriture. Votre répertoire hôte ne change jamais. |
| `rw` | Les écritures du conteneur vont directement dans votre répertoire hôte. |

Podman et Docker construisent `cow` à partir d'OverlayFS, que certains systèmes
de fichiers ne peuvent pas héberger. Lorsque Mjolnir trouve une source sur NFS,
SMB, FUSE, un système de fichiers de la famille FAT ou une autre surcouche,
l'assistant ne propose pas `cow` pour elle, et un répertoire attaché `cow` existant est
monté en lecture seule à la place, avec un avis pendant le lancement de la
session. Apple container et Docker via un partage de fichiers de VM montent eux
aussi les répertoires attachés `cow` en lecture seule, sur les hôtes locaux comme SSH.
Les répertoires attachés `rw` explicites restent inscriptibles.

Les nouveaux conteneurs de session Podman sans root s'exécutent avec l'uid et le
gid `0:0` dans l'espace de noms utilisateur par défaut de Podman. L'uid 0 du
conteneur correspond au compte qui exécute Mjolnir, de sorte que les
répertoires attachés en lecture-écriture, l'espace de travail et le cache mbx sont
inscriptibles et que les fichiers qui y sont créés vous appartiennent sur
l'hôte. Mjolnir définit `HOME=/home/hel` lors de la création de ces conteneurs.
Un shell de connexion root peut réinitialiser `HOME` à `/root`, le répertoire
personnel passwd du compte root ; Mjolnir écrit l'identité Git et les paramètres
de comportement hérités dans `/home/hel/.gitconfig`. La configuration Git
globale de session du worker inclut ce fichier par chemin absolu,
indépendamment du `HOME` du worker ou du harness. Le chemin d'inclusion est
enregistré avec les paramètres de lancement du worker et s'applique lorsqu'un
worker redémarre, reprend ou est mis à niveau. Les profils de harness restent
préparés sous `/var/lib/hel/profiles/<session>`. Cela évite de copier les
couches d'image et d'en changer le propriétaire. Les conteneurs existants
conservent l'utilisateur et le HOME enregistrés lors de leur création ; Podman
exec utilise ces valeurs par défaut enregistrées lorsqu'une ancienne session
arrêtée reprend, et la même inclusion de configuration Git par chemin absolu
s'applique. Docker et Apple container conservent leur comportement existant pour
l'utilisateur de l'image.

## Cache de compilation (mbx)

Les sessions Rust sur des cibles conteneur Podman et Docker peuvent partager un
cache de compilation [mbx](https://github.com/jdx/mr-boxington) par hôte de
conteneurs lorsque mbx 1.22.0 ou une version plus récente est installé sur cet
hôte Linux. mbx enveloppe Cargo : il recherche chaque action du compilateur dans
un magasin adressé par contenu et restaure la sortie en cache au lieu de
recompiler. La deuxième session qui compile un projet sur un hôte réutilise le
travail de la première.

Mjolnir l'active pour une session lorsque toutes les conditions suivantes sont réunies :

- La cible est Podman ou Docker, en local ou via SSH, y compris la cible Podman
  d'un hôte EC2 créé avec `mj ec2 create`. Apple `container` et les cibles bare
  n'ont jamais de cache de compilation.
- Le dépôt principal a un `Cargo.toml` à sa racine. Un espace de travail Cargo
  situé dans un sous-répertoire n'est pas détecté.
- Le répertoire de cache résolu se trouve sur un système de fichiers qui prend
  en charge les reflinks, ce qui rend la restauration d'une sortie en cache
  presque gratuite.
- L'hôte des conteneurs dispose de mbx 1.22.0 ou d'une version plus récente. Une
  installation absente ou plus ancienne laisse les sessions de cet hôte sans le
  cache partagé.

Le répertoire de cache se trouve sur l'hôte des conteneurs et est monté en
lecture-écriture dans le conteneur au même chemin absolu. Mjolnir n'y stocke
rien d'autre. Chaque session obtient, dans son répertoire de worker, sa propre
copie de l'exécutable de l'hôte sous le nom `mbx` : le moteur de conteneurs la
copie sur l'hôte des conteneurs (jamais via la machine qui exécute Mjolnir),
vérifie dans le conteneur qu'elle a la version attendue, puis la renomme à son
emplacement avant d'installer le lanceur Cargo de mbx. La copie est actualisée
chaque fois que le worker de la session est démarré, mis à niveau ou restauré,
de sorte qu'une mise à niveau de mbx sur l'hôte atteint une session en cours
d'exécution à son prochain redémarrage de ce type ; un build en cours
conserve l'exécutable qu'il a déjà ouvert. Si le mbx natif est absent ou trop
ancien, la session s'exécute sans le cache. Rien n'est synchronisé entre les
hôtes, et Mjolnir n'exécute jamais le ramasse-miettes de mbx : le mbx propre à
l'hôte et la collecte automatique dans les conteneurs sont les seuls collecteurs.

Les conteneurs lisent un snapshot de la configuration mbx de l'hôte, pris à
chaque lancement du worker d'une session et stocké dans le répertoire de
contrôle propre au conteneur (`/var/lib/hel/mbx-config`), que le montage partagé
ne couvre pas. Le snapshot garde `cache_dir` et `[target] root` aux valeurs
avec lesquelles le conteneur a été créé, car seuls ces chemins sont montés.
Modifiez le reste de la configuration de l'hôte comme d'habitude ; les sessions
prennent la modification en compte à leur prochain redémarrage.

Laissez l'éditeur de liens hors de la configuration de l'hôte : tout choix
d'éditeur de liens mbx, géré (`mold@<version>`) ou `path:`, fait passer
l'édition de liens de rustc par `clang`, si bien que chaque image de l'hôte
aurait besoin de clang, et un éditeur de liens `path:` devrait aussi exister à
ce chemin dans chaque image. Un projet qui veut un éditeur de liens plus rapide
en choisit un géré dans le `.mbx.toml` de son espace de travail et installe
clang via sa [recette de projet](/fr/project-environments/) :

```toml
# .mbx.toml at the repository root
[linker]
default = "mold@2.42.1"
```

### Paramètres

La mise en cache est activée par défaut là où elle est prise en charge.
Configurez-la sous **Machines → [machine] → Caches de compilation** dans
Paramètres, ou recherchez **mbx**, **cache** ou **cache de compilation**. Chaque
machine contrôle le cache partagé par ses environnements d'exécution de
conteneurs :

| Paramètre | Valeur par défaut si vide |
| --- | --- |
| Activé | Activé lorsque l'hôte dispose d'un mbx compatible et que le système de fichiers du cache prend en charge les reflinks. |
| Répertoire du cache | Le répertoire indiqué par la configuration mbx de l'hôte. Un mbx absent ou trop ancien n'obtient pas de cache de repli. |
| Limite de taille du cache | La configuration mbx propre à l'hôte. Configurez les limites sur la machine avec mbx. |
| Autorisations de compilation simultanées | Le paramètre de planificateur mbx de l'hôte, partagé par tous les builds de la machine. |
| Budget mémoire d'admission des compilations | Le paramètre de planificateur mbx de l'hôte. Il pondère l'admission des compilations simultanées ; ce n'est pas un plafond de mémoire strict. |

Les deux contrôles du planificateur se trouvent sous
`[machines.<id>.build_cache.scheduler]` dans `config.toml`. Laissez l'un ou
l'autre vide pour utiliser la valeur par défaut de mbx. La référence de
configuration documente les tailles de mémoire acceptées et l'option `none`.

L'ouverture de la page du cache de compilation d'une machine demande ces valeurs
à son hôte, de sorte que chaque champ vide affiche ce qu'une session y
utiliserait réellement, comme `/mnt/fast/mbx-cache`. Lorsque les sessions de cet
hôte s'exécutent sans le cache, la page en indique la raison. Si mbx est absent
ou trop ancien, installez-le ou mettez-le à niveau depuis
**Paramètres › Configuration › Machines**.

`mj doctor` vérifie la version du mbx natif sur chaque hôte Podman ou Docker
configuré lorsque le cache de compilation est activé. Une version absente ou trop
ancienne produit un avertissement indiquant que les sessions s'exécuteront sans
le cache partagé et renvoie vers **Paramètres › Configuration › Machines**.
L'avertissement ne fait pas échouer doctor, car le cache est facultatif.

Lorsque l'hôte possède `~/.config/mbx/config.toml`, Mjolnir en prépare une copie
privée pour la session et la lie dans le conteneur afin que mbx utilise les
paramètres propres à l'hôte. Si ce fichier
déplace `[target] root` hors du répertoire de cache, ce répertoire est lui aussi
monté en lecture-écriture à son propre chemin.

Dans la session, `cargo` est un petit lanceur qui invoque le mbx de la session
via son mode Cargo-shim pris en charge ; mbx trouve en dessous le vrai Cargo de
l'image. Le PATH de la session inclut aussi un lanceur `mbx` pour cette même
copie du cache.
`mbx stats` indique ce que contient le cache.

## Deux faits utiles

Si la CLI `gh` de la machine qui exécute Mjolnir est authentifiée, Mjolnir
synchronise en continu son jeton GitHub actif dans chaque session active non
locale. Cela inclut les conteneurs gérés, EC2, Podman via SSH et les cibles SSH
sans isolation, et permet à `gh` et aux push Git en HTTPS de fonctionner sans
copier de clés SSH. Le jeton n'entre jamais dans une archive de récupération.
Les cibles SSH sans isolation se trouvent donc dans le périmètre de confiance du
jeton ; les sessions localhost en sont délibérément exclues. Une connexion
slopcop sur cette machine atteint les mêmes sessions de la même façon, de sorte
qu'un agent peut y exécuter des vérifications `slopcop` sans se reconnecter.

Si Mjolnir ou l'hôte plante, les conteneurs qu'il gérait peuvent devenir
orphelins — toujours en cours d'exécution, mais plus suivis dans l'état de
Mjolnir. Utilisez `mj recover` pour les retrouver et les récupérer :

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
mj recover destroy --session <session-id> --target <target-id> --resource <container> --confirm <session-id>
```

`scan` liste les conteneurs gérés qui existent mais ne figurent pas dans l'état
de Mjolnir. `adopt` en reconnecte un à Mjolnir comme session suivie ; ajoutez
`--profile` et `--bundle` lorsque l'orphelin est antérieur aux marqueurs de
propriété de Mjolnir et ne peut pas être associé automatiquement à un profil et
à un bundle. `destroy` en supprime un sans l'adopter d'abord. Il faut lui passer `--resource` avec le nom du conteneur, indiqué dans la dernière colonne de `mj recover scan`. Sans `--resource`, `destroy` ne change rien et affiche la commande complète pour chaque conteneur qu'il pourrait supprimer. La valeur de `--confirm` doit
répéter exactement l'ID de session, par précaution contre la destruction du
mauvais conteneur.
Si une session a plusieurs conteneurs sur la cible, `adopt` a aussi besoin de `--resource`.
