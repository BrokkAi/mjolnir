---
title: Espaces de travail et bundles
description: Organiser les sessions Mjolnir, composer des projets multidépôts, utiliser des dépôts distants Git en réseau et comprendre la mémoire persistante des projets.
sourceHash: "efa0f473d8cd"
---

Les espaces de travail et les bundles répondent à des problèmes différents :

- Un **espace de travail** est une vue nommée du plan de contrôle. Il regroupe les sessions actives,
  les brouillons et l'état de lecture pour un contexte d'opérateur.
- Un **bundle** est une forme de projet configurée. Il indique à une cible gérée quels
  dépôts extraire et lequel est le répertoire de travail principal
  de l'agent.

Ils sont délibérément indépendants. Le même bundle peut être utilisé par des sessions de
plusieurs espaces de travail, et un espace de travail peut contenir des sessions issues de plusieurs bundles.
La mémoire persistante du projet suit l'identité du projet, et non le nom de l'espace de travail.

## Les espaces de travail organisent le tableau de bord

Exécutez `mj` pour ouvrir un espace de travail. S'il n'en existe aucun, Mjolnir en crée un qui porte le
nom du répertoire courant, puis laisse le tableau de bord prêt pour une nouvelle session
explicite. Sinon, il ouvre l'espace de travail demandé ou l'espace de travail ouvert le plus
récemment. Utilisez l'une de ces formes lorsque vous voulez choisir explicitement :

```console
mj workspaces
mj --workspace "Release work"
```

`--workspace` compare les noms sans tenir compte de la casse. Dans l'interface du terminal, un
volet Espaces de travail encadré de trois lignes se trouve au-dessus de Sessions. Son bouton `≡`
de droite ouvre le gestionnaire d'espaces de travail. Au clavier, placez le focus sur le volet Espaces de travail,
passez des onglets à `≡` avec `Tab` ou `Right`, puis appuyez sur `Enter` ;
`Shift-Tab` depuis le volet Sessions y mène aussi. La palette de commandes
liste aussi **Espaces de travail** (`prefix+shift+n`). Sélectionner un onglet, ou
appuyer sur une flèche pendant que les onglets des espaces de travail ont le focus, change immédiatement le filtre
des sessions actives. Les onglets sont des vues
locales : les sessions des autres espaces de travail continuent donc de s'exécuter indépendamment. La visionneuse
web affiche chaque espace de travail dans un onglet séparé. L'interface du terminal nécessite
au moins 60 colonnes.

Le gestionnaire peut créer, renommer et supprimer des espaces de travail, et récupérer des brouillons. Les noms
sont débarrassés de leurs espaces de début et de fin, doivent compter de 1 à 64 caractères Unicode, ne peuvent pas contenir de caractères de contrôle,
et sont uniques sans tenir compte de la casse. `Release work` et `release work` désignent donc
le même espace de travail. Supprimer le dernier espace de travail laisse le gestionnaire ouvert ;
Mjolnir ne crée pas de session automatiquement.

### Espaces de travail sans terminal

Un script n'a pas besoin du tableau de bord. `mj workspaces list` affiche les
espaces de travail, et `mj workspaces create <name>` en crée un — ou sélectionne celui
qui porte déjà ce nom : il peut donc être exécuté sans risque avant chaque session. Les deux
sont des clients minces de `GET` et `POST /api/v1/workspaces` ; consultez la
[référence de l'API HTTP](/fr/api-reference/#lister-les-espaces-de-travail).

`mj new` utilise l'espace de travail du répertoire de projet, ou l'unique espace de travail,
lorsqu'aucun espace de travail n'est nommé. Une instance neuve n'en a aucun ; créez-en d'abord un :

```console
mj workspaces create agents
mj new --workspace agents --project-directory . "Review this project"
```

L'endpoint HTTP de création de session ne peut déduire l'espace de travail que lorsqu'il en existe
exactement un. Aucune des deux interfaces ne crée d'espace de travail `default` implicite pour une nouvelle
session. Un simple `mj` crée toujours son premier espace de travail du tableau de bord à partir du nom
du répertoire courant.

### Ce qui appartient à un espace de travail

Un espace de travail détient la présentation active de :

- les sessions actives et leur ordre choisi ;
- les frontières de lecture propres à chaque client ;
- les brouillons des terminaux détachés ; et
- les brouillons de conversation propres à chaque navigateur.

L'état de lecture et les brouillons du navigateur sont propres à chaque client : ouvrir une session sur votre
téléphone ne consomme donc pas le marqueur de non-lu d'un autre terminal et ne vole pas son texte
non envoyé. Le démon reste le propriétaire des sessions elles-mêmes.

Les historiques suspendus sont des candidats globaux à la reprise. En reprendre un le déplace dans
l'espace de travail depuis lequel vous le reprenez, même si son ancien espace de travail a été supprimé.
C'est pourquoi supprimer un espace de travail par ailleurs vide n'efface pas l'historique des sessions
arrêtées.

### Supprimer en toute sécurité

Supprimer un espace de travail suspend d'abord ses sessions actives, en préservant des copies de récupération
vérifiées et en arrêtant leurs sous-agents Mjolnir. La confirmation
abandonne aussi les brouillons détachés et le texte non envoyé de la zone de saisie. Ce n'est qu'une fois toutes les suspensions
réussies que Mjolnir supprime l'espace de travail et ses brouillons.

Si une suspension échoue ou si la suppression est annulée, l'espace de travail et les brouillons restent ;
les sessions déjà suspendues restent suspendues. Réessayez après avoir résolu l'échec.
Les historiques de sessions conservés restent disponibles dans le sélecteur global de reprise et peuvent
être repris dans un autre espace de travail. Consultez [Durabilité et récupération](/fr/durability/)
pour les garanties de destruction et de récupération au niveau des sessions.

Les espaces de travail sont stockés dans `mj.sqlite3`, et non dans `config.toml`. N'ajoutez pas de
table `[workspaces]` au fichier de configuration.

## Les bundles définissent les projets gérés

Les cibles en conteneur, en conteneur via SSH et EC2 partent d'un bundle. Un bundle peut
contenir un seul dépôt ou assembler plusieurs dépôts en un monorepo
virtuel. Son `primary_repo` devient le répertoire de travail de la session ACP ; chaque
autre membre est fourni au harness comme racine d'espace de travail supplémentaire.

```toml
[bundles.product]
primary_repo = "app"

[[bundles.product.repositories]]
id = "app"
github = "acme/app"
destination = "app"

[[bundles.product.repositories]]
id = "shared"
local = "/home/me/src/shared"
destination = "shared"
```

Cela produit un espace de travail de cible qui ressemble conceptuellement à :

```text
<workspace-root>/
├── app/       ← primary working directory
└── shared/    ← additional workspace root
```

Les ID de bundle et de dépôt utilisent de 1 à 64 lettres ASCII, chiffres, `.`, `-` ou `_` ;
`.` et `..` ne sont pas valides. Les ID de dépôt doivent être uniques au sein du bundle, et
`primary_repo` doit désigner l'un d'eux.

Chaque dépôt déclare exactement une source :

- `github` accepte une URL Git sur n'importe quel hôte via HTTP(S), SSH (y compris
  `user@host:path`) ou `git://`, ainsi que la forme abrégée GitHub `owner/repository`.
  Mjolnir retire les informations d'utilisateur HTTP avant d'enregistrer la source. Les noms d'utilisateur SSH restent dans
  l'adresse. Les dépôts privés hors de GitHub n'ont pas encore de moyen de transmettre des identifiants dans
  les conteneurs.
- `local` désigne un dépôt Git côté contrôleur, par un chemin absolu, dont la configuration de dépôt distant en réseau
  est résolue à la création de la session. Ses commits locaux et sa copie de travail
  ne sont jamais copiés dans une session isolée.

`destination` est un chemin relatif non vide sous la racine du bundle. Il ne peut pas
contenir `.` ni `..`, et deux destinations ne peuvent pas se chevaucher. Par exemple, `api`
et `api/generated` ne peuvent pas coexister, car l'une contiendrait l'autre.

Pour un lancement isolé de `mj new --project-directory PATH`, Mjolnir lit
l'URL de fetch dans `origin` ou dans l'unique dépôt distant de la copie de travail sur l'hôte du contrôleur.
Un projet créé de cette façon utilise cette URL à la fois pour le fetch et le push. La vérification
préalable du lancement interactif affiche la destination du push.

Consultez la [référence de configuration](/fr/configuration/) pour toutes les formes de source
acceptées et toutes les règles de validation.

### Choisir les fichiers du projet dans l'assistant

Dans une nouvelle session du terminal ou web, choisissez un projet enregistré ou parcourez les dépôts.
Dans le terminal, **Ajouter un projet** ouvre le navigateur de fichiers pour un projet qui n'est pas enregistré.
Vous n'avez pas besoin de créer ni de nommer un bundle au préalable. Le sélecteur de projet propose :

- **Récents** : choisissez un projet sur lequel vous avez déjà travaillé.
- **GitHub** : parcourez les dépôts accessibles au compte GitHub déjà connecté
  sur l'ordinateur qui exécute Mjolnir, ou recherchez-les par nom. Si nécessaire, le sélecteur
  explique comment installer GitHub CLI ou s'y connecter sur cet ordinateur.
- **URL ou chemin** (terminal) ou **Coller une URL** (navigateur) : saisissez une URL Git,
  `owner/repository` ou le chemin d'un dépôt local existant. Les chemins locaux appartiennent
  à l'ordinateur qui exécute Mjolnir, et non au téléphone ou à l'appareil du navigateur.
- **Dossiers** (navigateur uniquement) : ouvrez des dossiers, remontez d'un niveau et choisissez un
  dépôt Git sans saisir son chemin. Ces dossiers appartiennent aussi à l'ordinateur
  qui exécute Mjolnir. Dans le terminal, saisissez le chemin dans **URL ou chemin** ; les
  noms de dossiers sont complétés au fil de la saisie.
- **Nouveau** (terminal) ou **Créer un nouveau dépôt GitHub** (navigateur) : créez un
  dépôt qui n'existe pas encore et commencez à y travailler.

### Démarrer un projet de zéro

Saisissez un nom pour le dépôt, ou `owner/name` pour le créer dans une
organisation. Mjolnir le crée avec la connexion GitHub CLI de l'ordinateur qui
exécute Mjolnir ; cette connexion doit donc être autorisée à y créer des dépôts. Le
dépôt est privé, sauf si vous sélectionnez **Public**, et commence avec un README afin
d'avoir une branche par défaut.

Sur une cible qui s'exécute directement sur une machine, saisissez le répertoire du projet et
sélectionnez **Créer un nouveau dépôt GitHub ici**. Choisissez un dossier qui n'existe
pas encore ; Mjolnir y clone le nouveau dépôt. Laissez le nom vide pour utiliser
celui du dossier. Via SSH, le clonage utilise le Git de cette machine, qui a besoin
d'une clé SSH ou d'un assistant d'identification pour GitHub ; Mjolnir le vérifie avant de
créer le dépôt.

Si le nom est déjà pris, ou si le dépôt a été créé mais qu'une étape suivante
a échoué, choisissez **Utiliser le dépôt existant** pour continuer avec lui. Mjolnir ne
supprime jamais un dépôt.

### Choisir un projet existant

Choisissez un dépôt pour passer directement au récapitulatif de la session. Mjolnir l'enregistre
pour la prochaine fois. Dans le terminal, **Utiliser plusieurs dépôts ensemble** vous permet de
sélectionner plusieurs projets. Dans le navigateur, choisissez **Sélectionner plusieurs dépôts**,
ajoutez des dépôts depuis GitHub, depuis des dossiers ou par une URL collée, puis choisissez **Utiliser le projet**.
Le premier dépôt est le dépôt principal, celui où l'agent démarre ; le retirer fait du
dépôt suivant le dépôt principal. Les configurations multidépôts existantes restent disponibles
en tant que projets enregistrés. Modifiez `config.toml` pour une disposition de dépôts personnalisée.

**Projets** enregistre l'ensemble complet des dépôts, le dépôt principal et la disposition.
Un sous-répertoire, un lien symbolique, un arbre de travail lié et l'URL GitHub correspondante désignent
le même dépôt. L'identité suit le dépôt distant de fetch suivi par la branche
par défaut : changer de branche de fonctionnalité ou utiliser un dépôt distant de push séparé ne
change donc pas le projet. Sélectionner un seul dépôt n'ajoute jamais les autres membres
d'un projet enregistré plus grand.

Lors de la première découverte, Mjolnir lit les répertoires de projet des dix sessions natives les plus
récentes de chaque répertoire personnel de harness configuré. Il n'importe pas ces conversations.
Les ouvertures ultérieures de Projets ou du sélecteur de répertoires brut s'actualisent à partir des nouveaux
enregistrements de session de Mjolnir. Les répertoires indisponibles sont signalés, les autres répertoires personnels continuent,
et **Réessayer la découverte** réessaie les candidats en échec. La résolution locale utilise Git ;
GitHub CLI ne reste nécessaire que pour l'intégration existante de navigation et d'authentification
GitHub.

Les définitions enregistrées équivalentes sont fusionnées. Les sessions existantes conservent leurs
ID de dépôt acceptés, leur disposition et leurs paramètres de fetch et de push, et leur historique reste
disponible via les anciens ID de projet. Les dispositions personnalisées et les dépôts principaux
différents restent des projets enregistrés distincts.

Les sessions isolées commencent à la branche par défaut du dépôt distant de fetch. Les commits locaux
non publiés et les modifications de la copie de travail sont exclus ; le récapitulatif affiche la source avant
le lancement. `git_ref` est obsolète et est refusé avec des indications de migration.

Les environnements d'exécution bare fonctionnent différemment. Une nouvelle session bare choisit un répertoire
absolu existant au lieu d'un bundle configuré. Un répertoire bare local peut être un simple
dossier ; un répertoire bare SSH doit être un projet Git avec au moins un commit. Le répertoire
choisi reste le répertoire de travail de la session. L'historique et la mémoire d'une session adossée à Git
partagent l'identité du dépôt avec un projet géré à un seul dépôt ;
les simples dossiers locaux utilisent leur chemin canonique comme identité de projet.
Le récapitulatif final propose **Créer une copie de travail isolée**, cochée par défaut pour une
copie de travail principale et décochée pour un arbre de travail lié existant. Lorsque cette option est cochée,
Mjolnir crée un clone indépendant propre à la session sous `.mj/clones/` et
laisse de côté les modifications de la copie de travail source. Lorsqu'elle est décochée, la session utilise
directement le répertoire choisi. Consultez
[Cibles](/fr/targets/#environnements-dexécution-bare).

## Dépôts GitHub

Les membres GitHub clonent la branche par défaut de leur source configurée. Pour les dépôts HTTPS
privés, Mjolnir cherche un jeton dans `GH_TOKEN`, puis `GITHUB_TOKEN`, puis
dans GitHub CLI authentifié. Le jeton actif est injecté dans les sessions gérées
non locales et tenu à l'écart des points de contrôle et des archives de récupération.

Podman local, Docker, Podman via SSH, Docker via SSH, Apple container et Apple
container sur une machine SSH maintiennent tous un cache d'objets Git en lecture seule sur
l'hôte des conteneurs, sous `~/.cache/mjolnir/git`. Mjolnir actualise un miroir bare,
crée un snapshot isolé par session avec des liens physiques vers les objets immuables, et
laisse le clone de la cible emprunter à partir de celui-ci. Si la mise en place du cache n'est pas disponible, le lancement se replie sur un
clone réseau ordinaire.

Le cache peut contenir des objets de dépôts privés et est créé avec des
permissions réservées à l'utilisateur. Les miroirs inutilisés sont élagués après 30 jours, et l'ensemble
des miroirs a un plafond souple de 20 GiB géré selon le principe du moins récemment utilisé. Les snapshots de session sont supprimés
avec leurs conteneurs.

## Chemins locaux et dépôts distants en réseau

Un membre de bundle `local` est un chemin côté contrôleur qui sert à résoudre sa configuration réseau
de fetch et de push. Mjolnir crée un clone de cible indépendant sur
la branche par défaut annoncée par le dépôt distant de fetch. L'`origin` de la cible conserve l'URL de fetch et la ou les
destinations de push configurées, y compris un dépôt de push séparé lorsqu'il en existe un.

La copie de travail source n'est jamais montée ni copiée dans la cible, et Mjolnir ne
fournit aucun service Git qui s'appuie sur elle. Les commits non publiés, les modifications indexées,
les modifications non indexées et les fichiers non suivis restent sur l'hôte. Si la source n'a pas de
dépôt distant en réseau utilisable, la création isolée échoue avant le provisionnement ; une session
locale sans isolation est la seule exception sans dépôt distant. Suspendre une session isolée enregistre son
point de contrôle et ne publie pas de branche dans la copie de travail de l'hôte. Les nouvelles
sessions adossées au réseau peuvent reprendre à partir de leur point de contrôle enregistré, y compris le travail
effectué après le clonage.

Les cibles gérées héritent d'une petite liste d'autorisation de paramètres Git utiles du contrôleur,
y compris l'identité, le comportement pull/rebase, le style de conflit, rerere et l'élagage.
Chaque nouveau clone utilise `push.default=current` afin qu'un push ordinaire publie la branche
de sa session vers la ou les destinations de push configurées. Les cibles n'héritent ni d'une configuration Git
arbitraire ni d'assistants d'identifiants.

## Comportement multiracine

Le dépôt principal est le `cwd` de la session. Les autres dépôts du bundle sont
envoyés via ACP comme répertoires d'espace de travail supplémentaires, afin qu'un harness capable puisse
raisonner sur l'ensemble sans prétendre que les dépôts forment un seul arbre Git.
Chaque dépôt conserve son propre `.git`, son origin, sa branche de session, son état modifié et
son contenu d'archive.

Muse Code ACP ne prend en charge qu'une seule racine d'espace de travail. Associez-le à un
bundle à un seul dépôt ou à un seul répertoire de projet bare, et n'ajoutez pas de répertoires
attachés. Les sept autres harness pris en charge, DSH compris, acceptent
les bundles multiracines.

Les répertoires attachés ne sont pas des membres du bundle. Ce sont des ressources supplémentaires
propres à chaque session, choisies dans l'assistant de création ou de reprise ; ils n'obtiennent pas d'origine Git
et ont un comportement de copie sur écriture ou de snapshot propre à chaque cible. Consultez
[Cycle de vie des sessions](/fr/sessions/) et [Cibles](/fr/targets/).

## Mémoire persistante du projet

Mjolnir fournit aux nouvelles sessions un petit stockage de connaissances persistant, propre au
projet. Il est partagé entre les harness et les sessions qui se résolvent vers la même
identité de projet :

- un dépôt GitHub est identifié par son propriétaire et son dépôt en minuscules ;
- un autre dépôt en réseau conserve le chemin de son serveur, sensible à la casse ;
- un dépôt sans dépôt distant en réseau utilise la racine canonique du dépôt,
  qualifiée par l'hôte pour les répertoires SSH ;
- les projets à un seul dépôt sans isolation et gérés partagent la mémoire du dépôt ; et
- un projet multidépôt inclut son dépôt principal, ses membres et sa disposition,
  indépendamment de l'ordre des membres.

Le nom de l'espace de travail ne fait pas partie de cette identité. Deux espaces de travail qui utilisent le même
projet partagent donc la mémoire du projet ; deux bundles différents ne la partagent pas simplement
parce que leurs noms d'affichage se trouvent être identiques.

### Ce que voit l'agent

Chaque session obtient un répertoire privé de mémoire du projet dans son profil de harness
préparé. Claude Code utilise son intégration native de mémoire de projet. Codex, Kimi
et Grok reçoivent le répertoire comme racine d'espace de travail accessible en lecture et en écriture et
utilisent leurs propres outils de fichiers pour le modifier. Muse peut y accéder directement, car son
bac à sable est désactivé. Le contexte de démarrage donne son chemin aux agents autres que Claude et
fournit les 200 premières lignes ou les 25 premiers KiB de `MEMORY.md` : gardez donc cet index court
et placez-y des liens vers des documents ciblés. Le serveur MCP `mj-memory` ne fournit que
des outils d'historique des sessions et de provenance du code.

Utilisez `list_sessions` pour parcourir l’historique, `summarize_actions` pour repérer les commandes récurrentes et `list_actions` pour examiner des exemples.

`search_history` recherche par défaut dans les sessions de premier niveau indexées de tous les projets,
et pas seulement dans la mémoire persistante du projet courant. Il utilise SQLite FTS5 avec la
racinisation Porter ; utilisez un `*` final pour les préfixes. Passez des ID de session pour restreindre
la recherche. `read_session` développe un résultat et parcourt page par page les messages indexés,
y compris des décalages pour les longs messages. Les snapshots indexés peuvent être en retard sur les sessions actives ;
les transcriptions des sous-agents ne sont pas indexées. Désactivez ces outils et la mémoire du projet
pour une session avec `mj new --no-project-memory`.

Pour chaque fichier de mémoire d'un agent autre que Claude, consignez un seul fait dans un document Markdown avec
un frontmatter pour `name`, `description` et `metadata.type`. Ajoutez une ligne
pointant vers chaque fichier dans `MEMORY.md`. Mettez à jour une note existante au lieu de
la dupliquer, et supprimez les notes erronées. Claude Code conserve ses conventions
de mémoire natives. Consultez [Limites des harness](/fr/profiles/#limites-des-harness).

Une session peut démarrer sans rien de tout cela. `mj new --no-project-memory` (ou
`"no_project_memory": true` dans l'API de création de session) n'ajoute aucun contexte de
démarrage, ne prépare aucun répertoire de mémoire, désactive la mémoire automatique de Claude Code et
laisse de côté les outils d'historique de `mj-memory`. Les sous-agents de la session héritent de ce
choix, et sa mémoire n'est ni lue depuis la copie canonique du projet ni synchronisée avec elle.
Le choix est enregistré avec la session et conservé lors de la reprise et du
déplacement. Les autres sessions ne sont pas affectées.

Pour un bundle multiracine, le contenu commun à tout le bundle se trouve à la racine virtuelle, et
le contenu propre à un dépôt peut se trouver sous `/roots/<repository-id>/`.
Le contexte de démarrage indique aussi à l'agent quel ID de dépôt correspond à chaque
racine d'espace de travail.

### Écritures, limites et synchronisation

Les fichiers de mémoire du projet sont synchronisés aux points de contrôle et ont ces limites :

- aucune limite de taille pour le snapshot de la mémoire du projet ; à partir du protocole de relais 44, les arborescences
  sont compressées avec gzip pour le transfert, dans la limite de trame de 8 MiB du relais ;
- 1 024 octets par chemin.

Les fichiers vides, les composants de chemin non sûrs, les segments de chemin cachés ou réservés et
le parcours de liens symboliques ne sont pas synchronisés. Supprimez un fichier de la réplique de la
session pour le retirer de la mémoire du projet au prochain point de contrôle.

Chaque session travaille sur une réplique privée. Aux points de contrôle, Mjolnir la combine
avec la copie canonique du contrôleur au moyen d'une fusion à trois voies ligne par ligne.
Les ajouts et les suppressions sont aussi synchronisés. Lorsque deux sessions modifient les mêmes lignes, un
modèle utilitaire disponible fusionne leurs modifications ; si aucun n'est disponible, la session
en cours de fusion l'emporte. Mjolnir ne crée pas de dossier de conflits.

La copie canonique se trouve sous :

```text
<MJ_DATA_DIR or platform data directory>/projects/<project-key>/memory/
```

La mémoire est un contexte d'arrière-plan, et non un état de projet faisant autorité. Il est demandé aux agents
de la vérifier par rapport à la copie de travail. N'y stockez pas d'identifiants ni d'autres
secrets ; elle est délibérément accessible à chaque session de ce projet
et se synchronise aux points de contrôle.

## Choisir la bonne portée

Utilisez un espace de travail pour « quelles sessions et quels brouillons est-ce que je veux dans cette vue ? ». Utilisez un
bundle pour « quels dépôts composent ce projet ? ». Utilisez la mémoire du projet pour
de petits faits durables que l'agent doit transporter d'une session à l'autre. Utilisez le dépôt
lui-même pour le code source, les documents de conception et tout ce qui relève de la
gestion de versions.
