---
title: Dépannage
description: Diagnostiquer la configuration de Mjolnir, l'authentification, le PATH, les touches du terminal, les cibles, l'accès web, les points de contrôle et la récupération.
sourceHash: "67a74cc3b6bb"
---

Commencez par le diagnostic de Mjolnir lui-même. Ses vérifications partagent le
code de validation de la configuration et des cibles utilisé lors de la
configuration et du lancement ; leurs corrections sont donc plus utiles qu'une
liste de contrôle générique de paquets.

## Commencer par doctor

Exécutez le rapport lisible par machine :

```console
mj doctor --json
```

Ensuite :

1. Suivez chaque vérification dont l'état est `fixable`.
2. Exécutez de nouveau `mj doctor --json`.
3. Recommencez jusqu'à ce qu'aucune vérification ne soit `fixable`.
4. Si vous utilisez des conteneurs, terminez par un test de bout en bout sur une cible jetable :

   ```console
   mj doctor --json --smoke
   ```

`--smoke` va au-delà des vérifications statiques des prérequis pour Podman,
Docker et Apple container, sur cette machine ou via SSH : il lance un conteneur
jetable, y exécute une commande, puis le supprime. Il n'effectue de test de
fumée d'un environnement d'exécution bare sur aucune machine. Le test Docker
vérifie aussi le chemin OverlayFS des répertoires attachés accessibles en écriture
et le nettoyage.

Pour confier le problème de façon autonome à un autre agent de code, générez
les instructions de la plateforme et joignez-y le dernier rapport JSON :

```console
mj doctor instructions --platform linux
# or
mj doctor instructions --platform macos
```

La sortie lisible de `mj doctor` est pratique dans un terminal ; le JSON
convient mieux pour les ID exacts des vérifications, l'automatisation et les
issues. Un avertissement peut tout de même compter, mais seul
`fixable` signifie que la boucle de doctor n'a pas convergé.

`mj doctor` signale un problème lorsque Git, sur le contrôleur ou sur une cible
bare SSH configurée, est antérieur à 2.39.5. Mettez à jour Git sur la machine
indiquée. Avec une version plus ancienne, la relecture avant push ne peut pas
relire un travail fusionné.

## La configuration est absente, invalide ou issue d'un build plus récent

Si `config.toml` n'existe pas, exécutez `mj` et ouvrez **prefix+s Paramètres**
pour ajouter ou détecter un profil d'agent. Les choix de cibles locales sont
fournis automatiquement. Les sessions en conteneur géré ont aussi besoin d'un
bundle ; une session bare choisit à la place un répertoire existant. Seul un
répertoire bare SSH doit être un projet Git commité.

Pour une erreur TOML, corrigez exactement le chemin et le type indiqués par
`mj doctor`. Le schéma de Mjolnir refuse les champs inconnus au lieu d'ignorer
silencieusement une faute de frappe. Consultez la
[Référence de configuration](/fr/configuration/) pour tous les champs.

Une version plus ancienne de Mjolnir refuse de charger une configuration écrite
en dernier par un build plus récent. Mettez Mjolnir à jour, ou utilisez le
build plus récent ; ne diminuez pas la valeur de `version` à la main.

## Un clone bare ne contient pas mes modifications locales

Lorsque **Créer une copie de travail isolée** est cochée pour une nouvelle
session bare, Mjolnir crée un clone indépendant. Les modifications de la source
n'entrent pas dans ce clone. Si vous vous attendiez à voir des fichiers non
commités du répertoire choisi, examinez-les à cet endroit, dans la copie de
travail choisie sur la cible locale ou distante :

```console
git -C <project-directory> status --short --untracked-files=all
```

Pour un clone adossé au réseau, commitez le travail, faites-en un push et
choisissez la branche qui le contient ; par défaut, c'est la branche par défaut
du dépôt distant. Pour travailler directement dans le répertoire choisi avec
ses modifications actuelles, décochez **Créer une copie de travail isolée** au
récapitulatif final. Consultez [Cibles](/fr/targets/#environnements-dexécution-bare)
et [Espaces de travail et bundles](/fr/workspaces-bundles/).

## Un profil de harness n'est pas authentifié

Exécutez la connexion par l'intermédiaire de Mjolnir afin qu'elle utilise le
répertoire personnel configuré du profil :

```console
mj login --profile <profile-id>
```

Si un seul profil existe, `--profile` est facultatif, mais le nommer lève toute
ambiguïté. Exécutez ensuite de nouveau `mj doctor --json`. Si doctor ne signale
toujours aucune authentification utilisable :

- vérifiez que `[profiles.<id>].home` pointe vers le répertoire personnel
  utilisé par ce compte de harness ;
- assurez-vous que la connexion du harness s'est terminée et a écrit son
  marqueur d'authentification habituel dans ce répertoire personnel ;
- vérifiez que le type du profil correspond aux fichiers du répertoire
  personnel ; et
- résolvez tout échec lié à l'exécutable ou au `PATH` avant de recommencer la
  connexion.

Un profil DSH n'a pas de connexion, et `mj login` le refuse. Il s'authentifie
avec `DEEPSEEK_API_KEY` : la clé enregistrée dans le `.credentials.yaml` propre
à DSH, puis l'environnement avec lequel Mjolnir a démarré, puis `.env` dans le
répertoire personnel de DSH, puis l'`environment` du profil ; `mj doctor` et la
session refusée indiquent comment la fournir. Exportez la clé avant d'exécuter
`mj`, ou exécutez `mj daemon restart` après l'avoir exportée dans un nouveau
shell.

Pour des sessions Claude Code sans surveillance ou simultanées, préférez un
setup-token à longue durée de vie :

```console
mj login --profile <claude-profile-id> --setup-token
```

Il évite que des copies de session concurrentes tentent de renouveler la même
autorisation d'actualisation OAuth à usage unique. Le comportement des
identifiants et ses limites sont expliqués dans [Limites de
sécurité](/fr/security/) ; les champs des profils se trouvent dans [Profils et
harness](/fr/profiles/).

### L'authentification GitHub échoue dans une cible

Vérifiez d'abord le contrôleur :

```console
gh auth status
```

Mjolnir synchronise le jeton `gh` actif dans les sessions non locales actives.
Il ne copie pas les clés SSH, et les sessions locales sans isolation sont
exclues de cette synchronisation du jeton. Authentifiez `gh` sur le contrôleur,
attendez la synchronisation suivante et utilisez des URL Git HTTPS dans les
cibles isolées.

Pour un dépôt configuré avec `local`, les sessions isolées résolvent ses dépôts
distants réseau par défaut pour le fetch et le push. Vérifiez ces URL ainsi que
la branche par défaut annoncée par le dépôt distant de fetch. Les commits locaux
non publiés et les fichiers modifiés ne sont pas copiés : nettoyer l'arbre de
travail de l'hôte ne corrige donc pas un échec d'authentification distante. Les
dépôts sans dépôt distant réseau nécessitent une session locale sans isolation.
Les anciens points de contrôle à pont vers l'hôte ne peuvent pas être repris ;
démarrez une nouvelle session adossée au réseau. Consultez [Espaces de travail
et bundles](/fr/workspaces-bundles/).

## Le harness existe dans un shell, mais Mjolnir ne peut pas le lancer

Mjolnir démarre le shell du compte une fois par worker pour connaître
l'environnement qu'une session doit avoir, et il le démarre comme le fait un
terminal : en tant que shell de connexion interactif. Les fichiers de démarrage
que lit un terminal — `~/.zprofile` et `~/.zshrc` pour zsh ; `~/.bash_profile`
et `~/.bashrc` pour bash ; ou `~/.tcshrc`/`~/.cshrc` et `~/.login` pour
tcsh/csh — sont eux aussi lus ; un outil qu'un gestionnaire de versions tel que
nvm, pyenv, asdf ou mise place dans le `PATH` est donc visible des sessions.

Deux choses diffèrent tout de même de votre terminal. Un alias ou une fonction
du shell ne fait pas partie de l'environnement : un outil qui n'existe que sous
forme d'alias ou de fonction ne peut donc pas être lancé par une session. Et un
worker conserve l'environnement qu'il a découvert à son démarrage : après avoir
modifié un fichier de démarrage, arrêtez puis reprenez la session plutôt que
d'attendre d'un worker en cours d'exécution qu'il le relise.

`mj doctor` indique quel shell démarrent les sessions, combien de temps ce
démarrage a pris, ainsi que les `node`, `npm` et `npx` que trouvera une
session. Utilisez-le lorsqu'un outil fonctionne dans votre terminal mais qu'une
session ne parvient pas à le lancer.

Un paramètre explicite du profil l'emporte sur la découverte :

```toml
[profiles.my-profile.environment]
PATH = "/opt/my-tools/bin:/usr/local/bin:/usr/bin:/bin"
```

Après avoir modifié l'environnement d'un profil, redémarrez le worker ou
arrêtez puis reprenez la session ; un worker déjà en cours d'exécution ne
relit pas en permanence les fichiers de démarrage du shell. Les sessions bare
sur cette machine et via SSH ne lancent pas un harness ambiant depuis ce
chemin : elles utilisent exactement la version gérée par Mjolnir, et les
harness basés sur Node réutilisent un Node.js compatible de l'hôte. DSH gère
`@brokkai/dsh-acp@0.8.4` dans son cache de harness et a besoin de Node.js 24.9
ou d'une version plus récente ; Mjolnir fournit un Node.js 24.24.0 géré si
nécessaire. Un `dsh-acp` compatible déjà présent dans le `PATH` peut être
réutilisé. Kimi, Grok, Muse et OpenCode téléchargent et vérifient de même leurs
artefacts épinglés sans nécessiter `curl`, `tar` ni un programme d'installation shell du
fournisseur. Mjolnir n'invoque jamais sudo pour configurer un harness.

Les images de conteneur doivent exposer les outils nécessaires dans le `PATH`
ordinaire de l'image. Les commandes shell `!` demandées par l'agent utilisent
`bash -lc` : leur environnement peut donc différer de celui du worker et du
pont. Cette distinction explique le cas courant où `!which tool` réussit alors
que le lancement de la session signale que l'outil est absent. Consultez
[Images de conteneur personnalisées](/fr/custom-images/) et les champs des
profils dans la [Référence de configuration](/fr/configuration/).

## La touche préfixe ne fait rien

Les commandes globales de Mjolnir s'exécutent à partir d'une touche préfixe à
la manière de tmux (`ctrl+b` par défaut) : appuyez dessus, relâchez-la, puis
appuyez sur la lettre de la commande. Si appuyer dessus ne fait rien, quelque
chose entre votre clavier et Mjolnir l'intercepte :

- **tmux ou GNU screen**, utilisés avec leur propre préfixe par défaut
  (`ctrl+b` pour tmux, `ctrl+a` pour screen), consomment la touche avant que
  Mjolnir ne la voie. Appuyez deux fois dessus pour transmettre la touche
  telle quelle, comme vous le feriez pour atteindre depuis le multiplexeur le
  raccourci propre à toute autre application sur cette touche ; ou définissez
  un autre `prefix` dans `[keys]` pour que les deux outils cessent d'entrer en
  conflit.
- Un émulateur de terminal ou un environnement de bureau peut aussi associer
  la même touche de façon globale ; vérifiez ses paramètres de raccourcis
  clavier si l'explication liée au multiplexeur ne s'applique pas.

Un simple `?` ouvre toujours l'aide lorsque le focus est hors du volet Prompt,
indépendamment du préfixe. Consultez [Interface du
terminal](/fr/terminal-surface/#touche-préfixe) pour la table complète des touches
par défaut et la [Référence de configuration](/fr/configuration/#touches-keys)
pour réaffecter le préfixe.

## Une modification de `[keys]` n'a pas pris effet

Une entrée `[keys]` invalide est une erreur de configuration comme une autre,
et elle nomme le champ exact. Au démarrage, elle est fatale : Mjolnir refuse de
s'exécuter tant que le fichier n'est pas corrigé. Lorsque Mjolnir s'exécute
déjà, le démon recharge `config.toml` en permanence mais conserve la dernière
configuration valide et se contente de consigner un avertissement lorsqu'un
rechargement échoue ; une modification erronée peut donc donner l'impression
que rien ne s'est passé plutôt que celle d'une erreur. Exécutez `mj doctor`
pour voir l'erreur de validation actuelle, ou redémarrez Mjolnir pour qu'elle
soit signalée au démarrage.

## Une cible conteneur ne démarre pas

Exécutez le test de fumée avant de modifier la configuration de Mjolnir :

```console
mj doctor --json --smoke
```

Suivez ensuite le résultat propre à la cible :

- **Podman :** il doit fonctionner sans root et disposer d'une
  correspondance d'UID/GID subordonnés valide. Exécutez
  `podman info --format json` avec le même utilisateur que celui qui exécute
  Mjolnir et vérifiez que `host.security.rootless` vaut true et que
  `host.idMappings.uidmap` couvre les ID 0 et 1 du conteneur, puis suivez
  [Podman pour Mjolnir](/fr/podman/). Pour les sessions en conteneur sous
  macOS, utilisez Docker ou Apple container.
- **Docker :** la CLI doit joindre un démon Linux. Les répertoires attachés en
  copie sur écriture nécessitent une prise en charge fonctionnelle d'OverlayFS
  sur l'hôte du système de fichiers du démon. Exécutez `docker info` et suivez
  [Docker pour Mjolnir](/fr/docker/).
- **Apple container :** le contrôleur doit être un Mac Apple silicon sous
  macOS 26 ou une version plus récente. Mjolnir démarre automatiquement un
  service arrêté lors du lancement d'une session et installe le noyau par
  défaut si nécessaire. Consultez [Apple container](/fr/apple-container/).
- **Apple container via SSH :** exécutez
  `ssh <destination> /usr/local/bin/container --version` et
  `ssh <destination> /usr/local/bin/container system status --format json`
  avec l'utilisateur configuré. Installez le paquet signé sur un Mac Apple
  silicon sous macOS 26 ou une version plus récente. Mjolnir démarre un service
  arrêté au lancement. Mjolnir trouve `container` via le `PATH` système du Mac :
  aucune configuration du shell n'est donc nécessaire. Consultez
  [Apple container](/fr/apple-container/).
- **SSH Podman :** exécutez les vérifications des prérequis et de l'image
  Podman sur l'hôte distant, avec le même utilisateur que celui choisi par SSH.
  Consultez [SSH et SSH Podman](/fr/ssh/).
- **EC2 :** vérifiez l'hôte avec `mj ec2 list --region <region>`, puis
  vérifiez sa connexion SSH et son environnement d'exécution Podman. Consultez
  [AWS EC2](/fr/aws/).

Si l'environnement d'exécution fonctionne mais pas le pont du harness, il
manque probablement à l'image un binaire nécessaire, une version de Node, des
répertoires Mjolnir accessibles en écriture ou un `PATH` de processus
ordinaire. Comparez-la avec le contrat décrit dans [Images de conteneur
personnalisées](/fr/custom-images/).

### Un répertoire attaché est passé en lecture seule

C'est le comportement attendu lorsque Mjolnir détecte un système de fichiers
qui ne peut pas héberger sans risque sa couche en copie sur écriture,
notamment NFS, SMB, FUSE, les systèmes de fichiers de la famille FAT et un
OverlayFS déjà empilé. L'avis de lancement nomme le système de fichiers
détecté.

Déplacez la source vers un système de fichiers Linux local compatible si des
écritures sont nécessaires, ou laissez-la en lecture seule et écrivez les
résultats dans l'espace de travail de la session. Un répertoire attaché en copie sur
écriture accessible en écriture n'écrit jamais dans la source d'origine.
Consultez [Cibles conteneur](/fr/containers/).

## La visionneuse web est indisponible

Commencez par :

```console
mj daemon status
```

L'état comprend la version et le PID du démon, l'état de la visionneuse, son
URL, le code de connexion et la raison de tout repli sur l'adresse de bouclage.
Vérifiez ensuite ces cas :

- Si la visionneuse est désactivée, définissez `phone.enabled = true` et
  exécutez `mj daemon restart`.
- Sans TLS de confiance, la visionneuse ne sert délibérément que sur
  `http://127.0.0.1:3765` par défaut. Elle n'est pas joignable depuis un autre
  appareil.
- L'accès automatique par le tailnet nécessite Tailscale MagicDNS et les
  certificats HTTPS. Activez-les, puis exécutez `mj daemon restart`. La
  première émission d'un certificat peut prendre environ 30 secondes.
- Un TLS explicite nécessite à la fois `phone.tls_cert` et `phone.tls_key`.
  Mjolnir refuse une écoute en clair sur une adresse autre que celle de
  bouclage, ainsi qu'une paire de clés à moitié configurée.
- Cinq codes à six chiffres incorrects déclenchent un blocage de 30 secondes ;
  les blocages répétés s'allongent jusqu'à une heure. Attendez la fin du
  blocage signalé plutôt que de réessayer en continu.

Consultez [Interface web](/fr/web-viewer/) pour la configuration,
[Limites de sécurité](/fr/security/) pour son modèle d'authentification et la
[Référence de configuration](/fr/configuration/) pour `[phone]`.

## Les exports de bundle ou les mises à niveau restent en attente

Les exports de bundle à chaud et le remplacement des workers nécessitent un
moment de repos. Une session n'est pas au repos tant que l'un de ces éléments
subsiste :

- un prompt utilisateur actif ou un tour autonome du harness ;
- un prompt ou un changement de configuration en file d'attente ;
- une commande shell de l'utilisateur ;
- un terminal ou une commande en arrière-plan détenus par l'agent ; ou
- une barrière de point de contrôle déjà en cours.

Examinez la session choisie et sa file d'attente. N'annulez que le travail que
vous acceptez d'interrompre ; une commande en arrière-plan peut être un vrai
travail de l'agent même après la dernière réponse visible. Une fois que tout le
travail est terminé, les mises à niveau des workers constatent automatiquement
l'état inactif ; relancez un export de bundle différé. Lisez [Durabilité et
récupération](/fr/durability/) pour les garanties exactes.

## La suspension a échoué ou une session doit être récupérée

Une suspension normale ne détruit une cible que si son archive de récupération
passe les contrôles de somme de contrôle et de frontière. Un échec de
suspension est donc normalement non destructif : lisez l'erreur exacte de point
de contrôle ou de cible, réparez le problème de stockage ou de connexion, puis
choisissez **Réessayer la suspension** dans la boîte de dialogue d'échec, ou
exécutez de nouveau **Suspendre la session…** depuis la palette de commandes.
Si un nouveau point de contrôle reste impossible mais qu'une archive vérifiée
plus ancienne existe, la boîte de dialogue d'échec propose aussi **Abandonner
les modifications depuis le point de contrôle…**. Cette action supprime la
cible active sans nouvelle archive et peut faire perdre toute modification
postérieure à l'ancien point de contrôle, mais laisse la session reprenable.
**Détruire la session…** est différent : cette action supprime définitivement
la cible, l'archive et l'enregistrement.

Si une cible gérée s'exécute toujours mais a disparu de l'état du contrôleur,
lancez une analyse sans la modifier :

```console
mj recover scan --json
```

Adoptez la ressource exacte que vous reconnaissez :

```console
mj recover adopt --session <session-id> --target <target-id>
```

Les ressources créées avant les marqueurs de propriété actuels peuvent aussi
nécessiter `--profile` et `--bundle`. L'adoption se reconnecte au worker
existant et à son journal plus récent sur la cible ; une reprise à partir d'une
seule archive peut être plus ancienne.

Une session peut avoir plusieurs conteneurs sur une cible, par exemple après un déplacement interrompu. `scan` liste alors chaque conteneur avec son nom dans la dernière colonne. `adopt` ne choisit pas entre eux : il liste les noms et ne change rien. Relancez la commande avec celui que vous voulez :

```console
mj recover adopt --session <session-id> --target <target-id> --resource <name>
```

Ne détruisez une ressource non suivie qu'après avoir confirmé que c'est la
bonne et qu'aucun travail plus récent ne doit être récupéré :

```console
mj recover destroy \
  --session <session-id> \
  --target <target-id> \
  --resource <name> \
  --confirm <session-id>
```

La valeur de confirmation doit répéter l'ID complet de la session. `--resource` prend le nom du conteneur ou l'ID de l'instance EC2 dans la dernière colonne de `scan`, et seul un worker exécuté sur une cible SSH bare, sans conteneur ni instance EC2, est détruit sans cette option. Sans `--resource`, `destroy` ne change rien et affiche la commande complète pour chaque conteneur ou instance qu'il pourrait supprimer. Pour les
sessions arrêtées, perdues ou pouvant être réessayées déjà présentes dans le
tableau de bord, utilisez les actions de reprise et de récupération décrites
dans [Cycle de vie des sessions](/fr/sessions/).

## L'historique natif est absent, mais la copie de travail a survécu

Lorsque l'historique natif du fournisseur d'une session est perdu (par exemple
après la perte de la couche accessible en écriture d'un conteneur ou la
suppression du répertoire personnel d'un harness) et qu'aucun point de contrôle
de récupération correspondant n'existe, Mjolnir refuse de démarrer une
conversation vierge sous l'ancien ID de session. Il laisse la session en
`Error`, conserve la copie de travail qui a survécu et conserve la
transcription canonique de Mjolnir. Réessayer `mj resume` ne recréera pas
l'historique natif manquant.

Gardez la session en échec intacte jusqu'à ce que le travail soit sauvé.
N'exécutez pas `mj destroy` en premier.

Lisez la transcription qui a survécu depuis le stockage du contrôleur :

```console
mj transcript --session <old-id>
```

Une session de remplacement peut aussi lire la conversation précédente avec
l'outil `read_session` de `mj-memory`.

Retrouvez l’ID de session avec `mj history sessions`. Consultez les appels en échec avec `mj history actions --session <old-id> --failed`.

Examinez les modifications avec `mj diff --session <old-id>`.

Lorsque la configuration Git de la session a survécu, faites un push d'une
branche de récupération et démarrez une nouvelle session sur celle-ci :

```console
mj export --session <old-id> --kind branch --branch recovery/<old-id>
mj new --workspace <workspace> --bundle <bundle> --branch recovery/<old-id> "Continue from session <old-id>..."
```

Lorsque le travail n'est pas commité, que vous n'avez pas d'accès en push ou
que la racine du worker a été effacée (par exemple parce que la couche
accessible en écriture du conteneur a été perdue), exportez un patch, ou un
bundle Git pour l'historique commité, et récupérez les éventuels fichiers non
suivis. Apportez-les dans une nouvelle session :

```console
mj export --session <old-id> --kind patch --out recovery.patch
mj fetch --session <old-id> --path <untracked-path>
mj new --workspace <workspace> --bundle <bundle>
mj put-file --session <new-id> --path recovery.patch recovery.patch
```

Appliquez `recovery.patch` dans la nouvelle session. Sur une cible bare,
démarrez directement une nouvelle session sur le répertoire qui a survécu avec
`mj new --workspace <workspace> --project-directory <path>`.

`mj diff`, `mj export --kind patch`, `mj export --kind bundle` et `mj fetch`
installent automatiquement le worker de contrôle lorsque l'ancien binaire du
worker a été effacé avec la couche du conteneur. `mj export --kind branch`
nécessite que la configuration Git de la session soit toujours présente sur la
cible.

Après avoir vérifié la session de remplacement, supprimez la session en
échec :

```console
mj destroy --session <old-id>
```

La destruction indexe la conversation dans l'index de l'historique avant de
supprimer les ressources de la session en échec. Consultez
[Ce qui survit à une défaillance](/fr/durability/#ce-qui-survit-à-une-défaillance) pour les
garanties qui l'entourent.

## Notifications et Web Push

Vérifiez l'autorisation de notification du système d'exploitation et
l'autorisation de notification du navigateur pour le site. Web Push nécessite
un contexte sécurisé : utilisez HTTPS, ou HTTP sur l'adresse de bouclage de la
machine locale. Sous iOS, ajoutez l'interface web à l'écran d'accueil et
ouvrez-la depuis celui-ci. Vérifiez l'état des notifications push de
l'appareil et testez la remise dans l'interface web ; consultez
[Notifications](/fr/notifications/).

## Dictée vocale

Si la dictée est indisponible, installez `mj-voice-worker` à côté de `mj` ou
définissez `MJ_VOICE_WORKER` sur son exécutable. Autorisez l'accès au
microphone et vérifiez le périphérique d'entrée choisi ; WSL peut avoir besoin
d'un serveur Pulse WSLg joignable. En cas d'échec de la transcription,
vérifiez l'erreur signalée, qui nomme ce avec quoi le démon a transcrit. Sans
profil Codex connecté avec ChatGPT ou disposant d'une clé d'API OpenAI, c'est
le moteur vocal propre au démon qui transcrit, et la première dictée attend le
téléchargement d'environ 250 MB depuis GitHub : un téléchargement en échec est
signalé et la dictée suivante réessaie. Ce moteur a besoin de la bibliothèque
standard C++ (`libstdc++`) sur un hôte de démon Linux. Consultez
[Dictée vocale](/fr/terminal-surface/#dictée-vocale).

## Quel build s'exécute

Le client dans lequel vous tapez les commandes et le démon auquel il parle sont
des programmes distincts et peuvent être de versions différentes ; un rapport de
bogue doit donc nommer les deux.

- **Le client :** `mj --version` affiche la version, par exemple `mj 3.2.0`.
- **Le démon :** `mj daemon status` affiche le build du démon sur sa première
  ligne, par exemple `(version 3.2.0+3c17f6cd, committed ..., built ...)`.
  La ligne suivante indique `This daemon runs this build.` lorsque le client
  est ce même build ; sinon, elle décrit le build du client à côté de celui du
  démon.
- **Dans le tableau de bord :** le volet Espaces de travail affiche les deux.
  Sa bordure supérieure nomme le client (`MJOLNIR v3.2.0`) et sa bordure
  inférieure nomme le démon auquel le tableau de bord est rattaché
  (`daemon 3.2.0+3c17f6cd`). Le tableau de bord interroge le démon toutes les
  deux secondes : la bordure inférieure suit donc un démon remplacé pendant que
  le tableau de bord reste ouvert, et elle est vide tant qu'aucun ne répond.
  Une barre latérale étroite la raccourcit en `daemon 3.2.0`.
- **Dans la visionneuse web et le client de bureau :** tous deux sont servis
  par le démon ; la version qu'ils affichent (`Mjolnir v3.2.0`) est donc celle
  du démon.

Les versions jusqu'à 3.1.0 étaient compilées à partir du code source Rust
d'origine de Mjolnir ; consultez
[Passer d'une version Rust](/fr/install/#passer-dune-version-rust).

## Recueillir des diagnostics utiles

Lorsque les corrections intégrées ne suffisent pas, recueillez :

- `mj --version` et la première ligne de `mj daemon status`, le système
  d'exploitation, l'architecture, l'ID du profil de harness et l'ID de la
  cible (consultez [Quel build s'exécute](#quel-build-sexécute)) ;
- la dernière sortie de `mj doctor --json` ;
- l'erreur exacte de lancement, de point de contrôle, de reprise ou de la
  visionneuse ; et
- le `mj-daemon-*.log` le plus récent dans le sous-répertoire `logs/` du
  répertoire de données de la plateforme de Mjolnir, qui est le journal propre
  au démon de longue durée ; les fichiers `mj-tui-*.log` et `mj-cli-*.log` qui
  s'y trouvent correspondent à des exécutions plus brèves du tableau de bord et
  de commandes ponctuelles, conservées séparément.

Ne définissez `MJ_DATA_DIR` que si vous remplacez délibérément ce répertoire de
données de la plateforme. Les échecs de connexion au worker comprennent
l'enregistrement de sortie du worker et la fin de `worker.log` lorsque Mjolnir
peut encore joindre la cible : conservez donc la chaîne d'erreurs complète. Sous
Linux et macOS, un nouveau démarrage du worker conserve le journal de
l'exécution précédente sous le nom `worker.previous.log`, à côté du `worker.log`
courant ; sous Windows, chaque démarrage écrit son propre
`worker-launch-<id>.log`.

Ne joignez pas à une issue les fichiers d'authentification bruts des harness,
les jetons GitHub, les clés privées TLS, les archives de récupération ni un
répertoire personnel de profil complet. Les chemins et les empreintes non
secrètes des identifiants peuvent tout de même permettre une identification ;
relisez la sortie de diagnostic avant de la partager.
