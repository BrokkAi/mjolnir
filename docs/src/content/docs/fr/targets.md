---
title: Cibles
description: Comparer les cibles d'exécution locales, conteneur, SSH et AWS, et choisir le bon modèle d'isolation, de projet, de ressources et de cycle de vie.
sourceHash: "d8785739075f"
---

Un environnement d'exécution est un modèle d'exécution nommé sous
`[targets.<id>]`, qui désigne la machine sur laquelle il s'exécute sous
`[machines.<id>]`. Une session combine un [profil](/fr/profiles/), une cible, et
soit un [bundle](/fr/workspaces-bundles/#les-bundles-définissent-les-projets-gérés)
configuré, soit un répertoire de projet existant. La cible détermine où
s'exécute le travail, quelle isolation contient les actions sans restriction de
l'agent, comment l'espace de travail est créé et ce qui est supprimé après un
arrêt vérifié.

Les choix de cibles locales sont fournis automatiquement, et aucune commande de
configuration n'est nécessaire. Les sessions s'exécutent sur cet ordinateur
jusqu'à ce que vous indiquiez à Mjolnir un autre endroit où les exécuter.

## Exécuter sur une autre machine

Choisissez **Ajouter une machine** et saisissez la destination SSH de la
machine, comme vous le feriez après `ssh` : `user@host`, `host:port`, une
adresse `ssh://user@host:port` ou un `Host` de votre configuration SSH.
**Ajouter une machine** se trouve à chaque endroit qui liste où une session peut
s'exécuter :

- dans le volet Cibles du tableau de bord, à droite de sa ligne d'en-tête, et
  dans le menu sous son titre (**Ajouter une machine…**) ;
- à l'étape de la cible des assistants de nouvelle session, Reprendre et
  Déplacer (**Ajouter une machine…**) et, lorsqu'un assistant saute cette étape
  parce qu'il n'y a qu'un seul environnement d'exécution, à l'étape sur laquelle
  il arrive à la place, à côté d'une ligne qui indique où s'exécute la session ;
- dans la palette de commandes (**Ajouter une machine**) ;
- dans l'interface web et l'application de bureau, sur la page Cibles et sous
  la liste des cibles de Nouvelle session ;
- dans l'application de bureau, sous **Où s'exécutent les sessions** en bas de
  la barre latérale et dans la fenêtre vide.

La destination est tout ce dont Mjolnir a besoin. Il nomme la machine d'après
l'hôte (`builder` pour `ubuntu@builder.example.com`) et renseigne l'hôte,
l'utilisateur et, lorsque vous en indiquez un, le port. La connexion passe par
OpenSSH standard : les clés et les hôtes de rebond proviennent donc de votre
configuration SSH ; la page de la
machine dans **Paramètres → Machines** propose aussi un fichier de clé et des
arguments SSH supplémentaires.

Mjolnir demande à la machine ce qu'elle peut exécuter dès que vous saisissez la
destination, avec un seul appel SSH, et la page de la machine affiche la réponse
sous ses paramètres. Une machine qui répond obtient un environnement d'exécution
pour chaque élément qui y est trouvé : un worker bare, et Podman, Docker ou
Apple container lorsque l'un d'eux est installé. Une machine qui ne répond pas
est signalée avec la raison et la correction, par exemple installer votre clé
publique avec `ssh-copy-id` ; **Tester** sur sa page l'interroge de nouveau une
fois le problème corrigé.

Enregistrez, et les nouveaux environnements d'exécution apparaissent dans le
volet Cibles et dans les assistants. Un assistant que vous avez quitté pour
ajouter la machine se rouvre à son étape de cible ; dans l'interface web et
l'application de bureau, **Retour à Nouvelle session** ou **Retour aux Cibles**
vous y ramène une fois la machine enregistrée. Chaque fois que la configuration
gagne une machine, par l'un de ces moyens ou par une modification de
`config.toml`, le démon lui demande en arrière-plan ce qu'elle exécute, et un
avis indique ce qu'elle exécute ou pourquoi elle n'exécute rien.

## Utiliser un autre environnement d'exécution sur cet ordinateur

Installez Podman ou Docker (ou Apple container sur macOS 26 avec Apple silicon).
Mjolnir trouve le moteur lors de sa prochaine vérification et liste un
environnement d'exécution pour lui ; rien n'est à configurer. D'ici là,
l'assistant de nouvelle session et la page Cibles indiquent qu'aucun moteur de
conteneurs n'a été trouvé ici et qu'il suffit d'en installer un. **Détecter les environnements d'exécution**
interroge à la fois cet ordinateur et chaque machine, ajoute ce que chacun
exécute désormais et indique pourquoi il a laissé quelque chose de côté. Il se
trouve dans **Paramètres → Environnements d'exécution** dans le terminal et
l'interface web et, dans l'interface web et l'application de bureau, aussi sur
la page Cibles et sous la liste des cibles de Nouvelle session. **prefix+s Paramètres →
Environnements d'exécution** modifie l'image, la taille et les autorisations
d'un environnement d'exécution, et permet d'en désactiver un.

## Ce que Mjolnir vérifie

Mjolnir vérifie ce qui est présent au démarrage du tableau de bord, à chaque
ouverture du sélecteur de nouvelle session ou de reprise, et lorsque la
configuration gagne une machine, en arrière-plan. Il examine directement cet
ordinateur et chaque machine SSH avec un seul appel SSH, et ajoute ce qui est
nouveau : un environnement d'exécution pour chaque moteur qu'une machine
exécute nouvellement (Podman, Docker, Apple container ou un worker bare), sur
chaque machine. Les sélecteurs ne listent que ce que la dernière vérification y
a trouvé. Rien n'est affiché comme « en cours de vérification » : tant qu'une
réponse n'est pas arrivée, le sélecteur affiche la précédente, et la liste ne
change que lorsqu'une réponse arrive. Un environnement d'exécution qui a
disparu, comme un Docker arrêté ou un hôte qui n'a pas répondu, est omis et
signalé sous la liste avec la raison et la correction ; un environnement
d'exécution local standard dont le moteur n'a jamais été installé est omis sans
ligne propre, et lorsqu'aucun d'eux n'est installé, une seule ligne l'indique.
Une machine qui n'a toujours aucun environnement d'exécution en indique la
raison dans Paramètres, dans le sélecteur et dans `mj doctor`. Le lancement
vérifie toujours l'environnement d'exécution : un environnement qui disparaît
après la dernière vérification est donc refusé avec sa raison.

Un environnement d'exécution dont vous ne voulez pas reste désactivé avec
`enabled = false` ; la détection ne rajoute jamais un type que la machine a déjà
configuré, activé ou non :

```toml
[targets.builder-docker]
enabled = false
kind = "docker"
machine = "builder"
```

Paramètres → Environnements d'exécution propose la même case Activé. Un
environnement d'exécution désactivé est omis de tous les sélecteurs et refusé
par le lancement, la reprise et le déplacement ; les sessions qui s'y trouvent
déjà continuent de fonctionner. **prefix+shift+r** dans le tableau de bord
actualise la capacité des hôtes et vérifie de nouveau ce qui est présent.
**Actualiser** fait de même dans le menu situé sous le titre Cibles du tableau
de bord (cliquez sur le titre, ou appuyez sur `.` lorsque le volet a le focus).
Dans le même menu, **Ajouter une machine…** demande la destination SSH d'une
nouvelle machine, **Environnements d'exécution…** ouvre Paramètres →
Environnements d'exécution, et **Machines…** ouvre Paramètres → Machines. La
commande facultative `mj doctor --smoke` teste la création et la suppression de
conteneurs.

## Matrice des capacités

| Environnement d'exécution | Machine | Périmètre d'isolation | Projet de nouvelle session | Répertoires supplémentaires | Choix des ressources | Cycle de vie de la cible |
| --- | --- | --- | --- | --- | --- | --- |
| `bare` | `local` (machine contrôleur Linux, macOS ou Windows natif) | aucun | Répertoire local existant, éventuellement un clone Git isolé | non | géré par l'hôte | La machine et le répertoire choisi par l'utilisateur persistent ; un clone géré est archivé et retiré lors de la suspension. |
| `bare` | une machine `ssh` (hôte Linux distant nommé) | aucun au-delà de l'hôte et du compte | Répertoire Git distant existant, éventuellement un clone isolé | non | géré par l'hôte | L'hôte et le répertoire choisi par l'utilisateur persistent ; le clone géré et les zones de préparation sont retirés lors de la suspension. |
| `podman` | `local` (Linux, WSL2 ou Windows natif avec une machine Podman) | conteneur sans root | Bundle | montages en copie sur écriture ou en lecture seule | CPU et mémoire | Le conteneur et le stockage de l'espace de travail sont supprimés après un arrêt vérifié. |
| `podman` | une machine `ssh` Linux | conteneur sans root | Bundle | montages en copie sur écriture ou en lecture seule sur l'hôte distant | CPU et mémoire | Le conteneur distant et le stockage de l'espace de travail sont supprimés après un arrêt vérifié. |
| `docker` | `local` avec un démon Docker Linux (y compris une VM sous macOS, ou Docker Desktop sous Windows natif), ou une machine `ssh` | conteneur Docker | Bundle | vues OverlayFS en copie sur écriture ou en lecture seule | CPU et mémoire | Le conteneur et le volume d'espace de travail géré sont supprimés après un arrêt vérifié. |
| `apple-container` | `local` (macOS 26+ avec Apple silicon) | VM Apple container | Bundle | montages en lecture seule | CPU et mémoire | Le conteneur est supprimé après un arrêt vérifié. |
| `apple-container` | une machine `ssh` (macOS 26+ avec Apple silicon) | VM Apple container sur le Mac distant | Bundle | montages en lecture seule sur l'hôte distant | CPU et mémoire | Le conteneur distant est supprimé après un arrêt vérifié. |

« Arrêt vérifié » signifie que Mjolnir a créé une archive de récupération et
vérifié son SHA-256 sur le contrôleur avant de démanteler la ressource.
Consultez [Durabilité et récupération](/fr/durability/).

## Versions des harness

Mjolnir installe et met en cache ses harness aux versions épinglées pour chaque
session bare, sur cette machine, sur une machine SSH et sur une instance EC2.
Chaque session utilise une copie préparée des fichiers et identifiants de la
liste d'autorisation du profil choisi, tandis que son installation de harness
est gérée indépendamment
des commandes comme `codex` installées pour une utilisation native dans le
terminal. Les conteneurs utilisent les harness fournis par leur image.

Les nouveaux workers utilisent les versions livrées avec votre build de Mjolnir.
Mettez à niveau le worker d'une session existante pour adopter ces versions ;
les workers en cours d'exécution conservent leur installation actuelle jusqu'à
leur mise à niveau.

## Politique d'exécution

Mjolnir choisit le comportement d'approbation en fonction de l'environnement
d'exécution, puis le traduit dans les contrôles du harness choisi. *Guardian*
signifie que l'agent demande (ou qu'un relecteur automatique décide) avant les
actions risquées ; *yolo* signifie qu'il peut agir sans demander, ce qui n'est
sûr qu'à l'intérieur d'un bac à sable :

| Environnement d'exécution | Politique effective |
| --- | --- |
| `bare` sur `local` | Préserver les approbations configurées du profil et du harness. |
| `bare` sur une machine SSH, `permissions = "guardian"` | Préserver les approbations configurées. |
| `bare` sur une machine SSH, `permissions = "yolo"` | Sans contrainte. |
| Chaque environnement d'exécution de conteneurs | Sans contrainte à l'intérieur du périmètre d'isolation. |

La traduction sans contrainte est `agent-full-access` pour Codex,
`bypassPermissions` avec son bac à sable désactivé pour Claude Code, `auto` pour
Kimi Code, l'approbation systématique avec son bac à sable désactivé pour Grok
Build, et `"permission": "allow"` dans `opencode.json` pour OpenCode. DSH choisit
le `permission_mode` `allow` de dsh-acp. Tous ces modes approuvent chaque
action ; le mode de Kimi se trouve s'appeler `auto`, mais ce n'est pas un
gardien qui trie selon le risque.
Muse, à l'inverse, prépare `:ask-me`, choisit les approbations `allowAll`,
désactive la relecture automatique de muse-acp et ne désactive que le bac à
sable (`--disable-sandbox`) : il s'exécute donc sans vérification des
autorisations, comme les autres. Le gardien de Muse sur les cibles sans
isolation est cette même relecture, avec le bac à sable maintenu activé.

Codex, Claude Code, Grok Build, Muse Code et Antigravity apportent leur propre
gardien sur les cibles sans isolation. Le gardien de Claude Code est son mode
Auto, sauf si le profil règle
[`claude_permission_mode`](/fr/profiles/#choisir-le-mode-dautorisation-de-claude) sur
Accepter les modifications ou Manuel. Kimi Code demande avant d'utiliser des
outils selon ses règles d'autorisation, OpenCode demande avant chaque appel
d'outil susceptible d'atteindre l'extérieur de l'espace de travail (un hook que
Mjolnir ajoute ; par défaut, OpenCode ne demande rien), et DSH, avec le
`permission_mode` `ask` de dsh-acp, demande avant chaque écriture, commande et
appel d'outil MCP. Aucun des trois n'a de bac à sable ni de relecteur propre :
le [gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir) examine donc
chacune de ces demandes dans une session du même harness et du même modèle,
limitée à la lecture, et vous transmet la demande lorsqu'il ne peut pas décider.
Lisez [Limites de sécurité](/fr/security/) avant de choisir une cible sans
isolation ou `yolo`.

## Environnements d'exécution bare

Un environnement d'exécution bare choisit un répertoire de projet absolu
existant plutôt qu'un bundle. Un environnement d'exécution bare local accepte un
simple dossier ; un environnement d'exécution bare SSH exige un projet Git. Les
environnements d'exécution bare n'acceptent ni répertoires supplémentaires
attachés ni dimensionnement des ressources de conteneur.

Pour commencer un projet, saisissez un dossier qui n'existe pas encore et
sélectionnez **Créer un nouveau dépôt GitHub ici**. Consultez
[Démarrer un projet de zéro](/fr/workspaces-bundles/#démarrer-un-projet-de-zéro).

Sur `local`, ce répertoire n'a pas besoin d'être une copie de travail Git, Git
n'a pas besoin d'être installé, et un nouveau dépôt n'a pas besoin de son premier
commit. Un tel dossier est un projet à part entière, identifié par son chemin, et
toute la session y travaille. Rien le concernant n'est capturé dans un point de
contrôle et aucune restauration ne touche à ses fichiers, car le dossier vous
appartient et n'est pas une copie de travail gérée. Une copie de travail Git
avec des commits reste nécessaire partout où Mjolnir doit cloner ou déplacer le
projet dans un espace de travail de bundle, ainsi que sur les cibles SSH, qui
désignent un projet par le dépôt qu'il partage avec ses sessions.

La relecture capture les modifications à partir de l'historique Git : une
session dans un répertoire local sans copie de travail commitée est donc créée
avec la relecture désactivée. La page de relecture de Nouvelle session l'indique
avant que vous ne la créiez, `mj new` affiche le même avis et `/review status`
dans la session en donne la raison. `/review` indique qu'il n'a aucune
modification Git à capturer.

Git 2.39.5 ou une version plus récente est requis sur le contrôleur et sur les
cibles bare SSH. `mj doctor` vérifie les deux emplacements. La relecture avant
push ne peut pas relire un travail fusionné lorsque Git est plus ancien.

### Bare sur cette machine

```toml
[targets.localhost]
kind = "bare"
```

`machine` vaut `local` par défaut ; il est donc omis.

Le répertoire doit exister localement. Pour un projet Git, le récapitulatif
final propose **Créer une copie de travail isolée**. Cette case est cochée par
défaut pour une copie de travail principale et décochée pour un arbre de travail
lié existant ; vous pouvez changer l'un ou l'autre choix. Lorsqu'elle est
cochée, Mjolnir crée une copie de travail distincte sous
`.mj/clones/<session-id>`, sous la forme d'un clone indépendant, qui part de la
branche par défaut du dépôt distant (ou de la branche courante de la source s'il
n'y a pas de dépôt distant) et conserve le sous-répertoire choisi. Ses commits
et ses changements de branche ne déplacent pas les références de la copie de
travail source. Les modifications non commitées de la source restent dans la
copie de travail source.

Décochez-la pour utiliser directement le répertoire choisi. Le choix survit à
l'arrêt et à la reprise. Les dossiers simples sont utilisés directement, avec la
case désactivée.

L'environnement bare local s'exécute sur un contrôleur Linux, macOS ou Windows
natif. Il utilise le `mj-worker` natif installé à côté de `mj` (`mj-worker.exe`
sous Windows) : aucun worker Linux n'est donc nécessaire pour lui. Les cibles
conteneur et distantes ont toujours besoin d'un worker Linux statique ; consultez
[Installer Mjolnir](/fr/install/). Une session bare locale sur un contrôleur
Windows peut créer, suspendre, reprendre et retirer un clone géré sous
`.mj/clones/<session id>` ; un hôte Windows joint par SSH s'exécute toujours
uniquement dans la copie de travail sélectionnée.

Il n'y a aucune isolation de processus, de système de fichiers ou de réseau
entre le harness et votre compte sur le contrôleur. Le harness s'exécute à
partir d'une copie préparée du répertoire personnel du profil configuré, comme
sur toute cible, mais cette copie n'isole que son propre état : le harness peut
toujours lire tout votre répertoire personnel, y compris le répertoire personnel
du profil. N'utilisez cette cible que lorsque vous faites confiance à la fois à
l'agent et à sa configuration d'approbation.

### Bare sur une machine SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

L'assistant valide un répertoire Git existant sur l'hôte distant. Le même choix
**Créer une copie de travail isolée** et les mêmes valeurs par défaut
s'appliquent sur cet hôte. La machine distante persiste d'une session à l'autre.
Les clones créés par Mjolnir et les zones de préparation du worker et du profil
ont un cycle de vie géré ; un arbre de travail lié que vous avez choisi
vous-même reste le vôtre. `workspace_prefix` contrôle un chemin distinct, par
session, pour le cycle de vie et le nettoyage, et non le projet choisi ni
l'emplacement de son arbre de travail lié.

L'hôte n'a pas besoin d'un pont de harness préinstallé. Les workers installent
et réutilisent, dans le cache de l'utilisateur distant, la version exacte du
harness épinglée par Mjolnir ; un `dsh-acp` compatible déjà présent dans `PATH`
peut aussi être réutilisé. Les harness basés sur Node réutilisent une
installation Node.js compatible de l'hôte ; DSH exige Node.js 24.9 ou une
version plus récente, et Mjolnir fournit un Node.js 24.24.0 géré si nécessaire.
Kimi, Grok, Muse et OpenCode s'installent à partir d'artefacts téléchargés par
Mjolnir et vérifiés par somme de contrôle ; ils ne nécessitent ni `curl`, ni
`tar`, ni programme d'installation d'éditeur basé sur un shell. Mjolnir n'utilise jamais
sudo pour ajouter ces prérequis et ne se rabat jamais sur un autre exécutable de
harness trouvé dans le `PATH` distant.

`permissions` accepte `guardian` ou `yolo` et vaut `guardian` par défaut. Les
champs de connexion SSH de la machine incluent `identity_file` et `extra_args`.
Consultez [SSH et SSH Podman](/fr/ssh/) pour les prérequis de l'hôte, les
vérifications de connexion et le nettoyage des espaces de travail.

## Cibles conteneur

Toutes les cibles conteneur utilisent une image et acceptent les champs
facultatifs `pull_policy`, `platform`, `cpus`, `memory` et `environment` de la
cible. Si `image` est omis, elles utilisent
`ghcr.io/brokkai/mjolnir/session-base:latest`, l'image de session par défaut de
Mjolnir, basée sur Ubuntu 24.04, avec Node.js et les harness d'agent épinglés
préinstallés. Mjolnir installe le worker dans chaque session. Après le clonage,
l'étape **Installer les outils du projet** utilise mise pour installer les
outils déclarés par le dépôt, y compris les versions indiquées dans
`rust-toolchain.toml` et `.nvmrc`.

Utilisez [Environnements de projet](/fr/project-environments/) pour déclarer
les outils et `mj image build` pour publier une image où ces outils sont déjà
installés. L'affectation d'une image de projet remplace l'image de la cible pour
sa plateforme. Consultez [Cibles conteneur](/fr/containers/) et
[Images personnalisées](/fr/custom-images/).

### Podman

```toml
[targets.podman]
kind = "podman"
```

Podman sans root 4.0 ou plus récent s'exécute sous Linux ou WSL2, et sous Windows
natif au moyen d'une machine Podman. C'est le seul
environnement d'exécution dont le support de l'espace de travail est
configurable : un volume nommé par défaut, la couche du conteneur, ou un chemin
de l'hôte géré via un utilitaire fourni par l'opérateur. Podman en mode rootful
et une connexion distante configurée manuellement ne sont pas pris en
charge ; sous Windows, Mjolnir utilise lui-même la connexion sans root de la
machine. Consultez [Podman](/fr/podman/).

### Docker

```toml
[targets.docker]
kind = "docker"
```

Docker exige un démon Linux joignable. Mjolnir possède un volume géré pour
l'espace de travail de la session et utilise des volumes OverlayFS gérés pour
les répertoires supplémentaires inscriptibles. La surcharge `workspace_storage`
de Podman n'est pas acceptée. Consultez [Docker](/fr/docker/).

### Apple container

```toml
[targets.apple]
kind = "apple-container"
platform = "linux/arm64"
```

La CLI `container` d'Apple exige Apple silicon et macOS 26 ou une version plus
récente. Les répertoires supplémentaires sont montés en lecture seule ; les vues
OverlayFS inscriptibles et les surcharges de stockage d'espace de travail de
Podman ne sont pas disponibles. Consultez [Apple container](/fr/apple-container/).

Un environnement d'exécution `apple-container` sur une machine `ssh` s'exécute
sur ce Mac. Cela permet à un contrôleur Linux, ou à un Mac Intel, d'atteindre le
Mac Apple silicon voisin :

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Paramètres › Environnements d'exécution propose cet environnement d'exécution
lorsque la sonde trouve macOS 26 ou plus récent sur Apple silicon avec une
installation d'Apple container fonctionnelle. Mjolnir démarre un service arrêté
lors du lancement d'une session.

### Podman sur une machine SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"

[targets.remote-podman]
kind = "podman"
machine = "builder"
```

La machine porte la connexion SSH ; l'environnement d'exécution porte tous les
champs de conteneur Podman. Le conteneur et tout volume d'espace de travail se
trouvent sur l'hôte distant. Les sources des répertoires supplémentaires sont
donc des chemins sur cet hôte distant, et non sur le contrôleur. Consultez
[SSH et SSH Podman](/fr/ssh/).

Podman exige un hôte Linux. Sur un Mac atteint via SSH, utilisez Docker ou Apple
container. Mjolnir ajoute les répertoires de `/etc/paths`, de `/etc/paths.d` et
du préfixe Apple silicon de Homebrew après le `PATH` propre à la session SSH,
afin que ces commandes soient disponibles sans modifier les fichiers de
démarrage du shell.

## AWS EC2

Créez un hôte Podman persistant avec `mj ec2 create <instance-type> --zone us-east-1a --cpus 4 --memory-gib 8`.
La commande ajoute une machine SSH et une cible Podman. Les sessions partagent
cet hôte et son cache de compilation ; fermer une session supprime son
conteneur. `mj ec2 list --region us-east-1` liste les hôtes gérés et
`mj ec2 destroy <name> --region us-east-1` en résilie un.
Consultez [AWS EC2](/fr/aws/) pour les options de stockage, de ZFS, de réseau et
de cycle de vie.

## Bundles, clones et racines d'espace de travail

Les cibles gérées — Podman, Docker, Apple container, SSH Podman, SSH Docker,
Apple container via SSH — clonent un bundle configuré dans un nouvel espace de
travail de session. `primary_repo` est le répertoire de travail de l'agent et
chaque autre dépôt est une racine d'espace de travail ACP supplémentaire. Chaque
dépôt clone la branche par défaut de son dépôt distant réseau de fetch. Un
chemin `local` côté contrôleur ne fournit que ses destinations réseau de fetch
et de push configurées ; aucune connexion Git vers cette copie de travail n'est
créée.

Les sessions bare locales et SSH choisissent à la place un répertoire de projet
existant. Une session isolée à un seul dépôt peut être déplacée vers un arbre de
travail local sans isolation lorsque son dépôt source est disponible et contient
l'historique prérequis de l'archive.

Une session locale peut être déplacée ou reprise dans l'autre sens, vers une
cible isolée, lorsque sa copie de travail est une copie de travail Git complète
sur cette machine avec un dépôt distant réseau (`https` ou `ssh`). La cible
clone ce dépôt distant, et les commits sans push ainsi que les fichiers indexés,
non indexés et non suivis de la session sont restaurés par-dessus le clone. Une
copie de travail sans dépôt distant réseau reste limitée au bare : ajoutez un
dépôt distant (`git remote add origin <url>`) ou continuez à reprendre sur une
cible bare. Un sous-répertoire d'une copie de travail, une copie de travail
hébergée via SSH et un bundle à plusieurs dépôts ne peuvent devenir une seule
copie de travail dans aucun des deux sens. Un simple dossier local n'a pas de
dépôt à partir duquel cloner : il reste donc lui aussi limité au bare.

Muse Code prend en charge une seule racine d'espace de travail ACP : il exige
donc un bundle à un seul dépôt ou un seul répertoire de projet bare existant,
sans répertoires supplémentaires. Consultez
[Espaces de travail et bundles](/fr/workspaces-bundles/) pour la validation des
dépôts, l'état modifié, le cache Git et la mémoire de projet.

## Répertoires supplémentaires

Les parcours de nouvelle session et de reprise du terminal peuvent attacher des
répertoires qui ne font pas partie du bundle. Chaque répertoire attaché a une source
absolue, une destination absolue unique et sûre, et un choix de lecture seule.
La destination par défaut est `/mnt/<source-name>`.

| Cible | Emplacement de la source | Demande d'écriture |
| --- | --- | --- |
| Podman local | Hôte contrôleur | Vue en surcouche isolée de Podman. |
| Docker local | Hôte contrôleur | Volume OverlayFS géré. |
| Apple container | Hôte contrôleur | Rétrogradée en lecture seule. |
| SSH Podman | Hôte de conteneurs distant | Vue en surcouche isolée de Podman. |
| Bare local/SSH | — | Non prise en charge. |

Pour Podman et Docker, les systèmes de fichiers NFS, SMB, FUSE, de la famille
FAT et les surcouches existantes ne peuvent pas héberger sans risque la
surcouche demandée. Mjolnir les détecte et force le répertoire attaché en lecture seule,
en indiquant la raison. Les sources doivent être des chemins de répertoire
absolus, et les destinations des chemins absolus uniques et sûrs, sans remontée
vers le répertoire parent.

Les répertoires attachés sont un état par session dans `mj.sqlite3`, et non des champs
de cible dans `config.toml`. Ils peuvent être modifiés pour le prochain
environnement créé explicitement via la
palette de commandes (**prefix+:**) → **Paramètres du conteneur** là où c'est
pris en charge. Consultez [Cycle de vie des sessions](/fr/sessions/).

## CPU, mémoire et dimensionnement des instances

Pour voir combien de CPU, de mémoire et de disque il reste à chaque hôte avant
de lancer, exécutez `mj hosts` (consultez la [référence de la CLI](/fr/cli-reference/)) ;
le volet Cibles affiche les mêmes chiffres.

Les valeurs `cpus` et `memory` d'une cible conteneur sont des valeurs de repli
du backend pour les demandes de lancement qui ne fournissent pas d'allocation
par session. L'assistant du terminal ne part pas de ces valeurs : il commence
avec la taille mémorisée pour cet hôte physique ou avec une base de 4 CPU et
8 GiB. Cocher **Enregistrer comme dimensionnement par défaut** pour une nouvelle
session fait du choix de cette session la taille mémorisée pour l'hôte. La
taille minimale acceptée est de 2 CPU et 4 GiB. Le choix par session l'emporte
sur la valeur de repli. Plus tard, **Paramètres du conteneur** modifie la même
allocation en CPU et en GiB entiers.

Si vous modifiez uniquement la taille, Mjolnir peut mettre à jour le conteneur Podman ou Docker de la session sans réveiller le worker en pause. Effacer la taille personnalisée rétablit la taille par défaut de la cible. La suppression de toutes les limites ou la modification des répertoires attachés peut nécessiter la confirmation du remplacement du conteneur. Si la session n'a pas de conteneur, les paramètres s'appliquent à la prochaine création. La capacité de l'hôte tient compte de la taille appliquée.

Le type d'instance de l'hôte EC2 est choisi lors de la création de l'hôte. Les
cibles bare utilisent directement l'hôte et n'ont aucune limite de ressources
imposée par Mjolnir.

Ces choix sont des contrôles de capacité. Mjolnir additionne les limites de CPU
et de mémoire des conteneurs actifs qui partagent un hôte physique, en réservant
un cinquième de la RAM physique (au moins 2 GiB) au système d'exploitation. Une
surallocation du CPU produit toujours un avertissement et le lancement se
poursuit. Une surallocation de la RAM se poursuit elle aussi avec un avertissement
pour Docker et Podman : les limites cgroup sont des plafonds qu'un conteneur
inactif n'utilise pas. Seules les cibles `container` d'Apple traitent la RAM
comme un engagement ferme, car leurs VM ne rendent pas la mémoire libérée à
macOS. Pour ces cibles, la compression, le swap et la mémoire récupérable
n'augmentent pas le budget ; un budget indisponible ou incomplet entraîne le
refus du lancement. La création, la reprise et le déplacement partagent cette
politique. Mjolnir n'arrête ni ne suspend jamais de sessions automatiquement.

## Politique de téléchargement des images

Le `pull_policy` d'un conteneur accepte :

| Valeur | Comportement au lancement |
| --- | --- |
| `auto` | Utiliser l'image existante. Une image absente est téléchargée au démarrage du démon ; les tags mobiles éligibles sont aussi actualisés toutes les heures. Apple la résout pendant le provisionnement. |
| `always` | Actualiser pendant le lancement. |
| `newer` | Actualiser lorsque l'environnement d'exécution prend en charge une vérification limitée aux images plus récentes ; Docker la traite comme `always`. |
| `missing` | Télécharger uniquement si l'image est absente. |
| `never` | Ne jamais télécharger ; échouer si l'image est absente. |

L'actualisation d'une image laisse les conteneurs en cours d'exécution
inchangés. Les nouvelles sessions utilisent l'image actualisée ; les sessions
existantes nécessitent **Mettre à niveau le conteneur et redémarrer…** et un
acquittement explicite de la perte de la couche inscriptible. Redémarrer
conserve le conteneur et le système de fichiers actuels. Avec `auto`, les
références par digest restent épinglées et les tags versionnés restent en
cache : le démon télécharge l'une ou l'autre une seule fois si l'hôte ne l'a
pas, puis vérifie seulement qu'elle est toujours présente. Une image
`localhost/` ou `local/` ne peut pas être téléchargée depuis un registre : une
telle image absente est donc signalée une seule fois comme un échec plutôt que
retentée et signalée par un avis toutes les heures. Seul `never` exclut une
image du téléchargement au démarrage du démon.

## Environnement de la cible et environnement du profil

Pour les cibles conteneur, `[targets.<id>.environment]` devient l'environnement
à l'intérieur du conteneur de la cible. `[profiles.<id>.environment]` configure
le harness et le pont ACP. Les variantes de cible AWS et bare n'acceptent pas de
table d'environnement de cible, mais l'environnement du profil s'applique
toujours à leurs workers.

N'écrivez pas de secrets en clair dans l'une ou l'autre table : `config.toml`
est copié et lu comme une configuration ordinaire. Écrivez
`{ from_secret = "NAME" }` pour lire le fichier `secrets.toml` situé à côté, ou
`{ from_env = "NAME" }` pour lire l'environnement du démon ; consultez
[Secrets](/fr/configuration/#secrets-secretstoml). Utilisez le parcours de
connexion du harness pour les identifiants des fournisseurs et le parcours de
jeton GitHub du contrôleur pour l'accès à GitHub. Consultez
[Profils et harness](/fr/profiles/).

Une entrée d'environnement de cible en chaîne simple est transmise au moteur de
conteneurs sous la forme `--env`, de sorte que le conteneur l'enregistre. Ce
n'est pas le cas d'une entrée qui désigne un secret : le moteur n'en voit jamais
la valeur, si bien que `podman inspect` et les enregistrements de session du
démon ne contiennent que la référence. Mjolnir lit le secret à chaque lancement
d'un worker et le remet au worker, au harness et à ses shells via le
`launch.json` privé de la session. Un secret que vous renouvelez prend donc
effet au prochain Redémarrer de la session, et une référence qui ne se résout
plus arrête ce lancement avec une erreur qui la nomme.

La seule chose qu'une entrée issue d'un secret n'atteint pas, ce sont les
propres commandes de provisionnement de Mjolnir, qui s'exécutent dans le
conteneur avant que son worker n'existe (installation de Git et clonage du
projet). Placez une valeur dont ces commandes ont besoin, comme un paramètre de
proxy, dans la table sous forme de chaîne simple.

## Référence complète des champs

Les exemples ci-dessus omettent volontairement les champs facultatifs de
connexion et de stockage. Utilisez la [Référence de configuration](/fr/configuration/)
pour chaque champ accepté, les valeurs par défaut exactes et les contraintes de
validation. Utilisez [Dépannage](/fr/troubleshooting/) lorsqu'une cible semble
configurée mais échoue à sa vérification doctor ou à son lancement.
