---
title: Référence de la CLI
description: Commandes mj publiques pour le tableau de bord, la configuration, le diagnostic, la connexion, l'import, les points de contrôle, le contrôle du démon et la récupération.
sourceHash: "e8736811f42c"
---

Exécuter `mj` sans sous-commande démarre si nécessaire le démon propre à l'utilisateur et ouvre le tableau de bord du terminal. S'il n'existe aucun espace de travail, `mj` en crée un qui porte le nom du répertoire courant et le laisse prêt pour une nouvelle session explicite. Sinon, il ouvre l'espace de travail demandé ou le dernier espace de travail ouvert. L'interface du terminal a besoin d'au moins 60 colonnes, et de 80 pour que la barre latérale Sessions se place à côté de la conversation.

```text
mj [--instance <name>] [--workspace <name>] [command]
```

`mj --workspace <name>` sans commande ouvre le tableau de bord dans cet espace de travail. Placée avant une commande qui travaille dans un espace de travail, l'option s'applique à cette commande. Ce n'est pas une option globale : les commandes qui travaillent dans un espace de travail (`mj new`, `mj acp`, `mj sessions`, `mj events`, `mj resume` et `mj import`) acceptent aussi `--workspace <name>` après le nom de la commande, et les autres commandes la refusent à cet endroit. `mj new` et `mj acp` l'exigent. `mj sessions` et `mj events` n'affichent que cet espace de travail lorsqu'il est indiqué, et tous les espaces de travail sinon. `mj import`, ainsi que `mj resume --history` lorsqu'il importe la session d'un autre outil, y placent la session et en ont besoin lorsque l'instance compte plus d'un espace de travail.

`--instance` (`-i`, ou `MJ_INSTANCE`) est global et exécute une copie entièrement isolée — configuration, base de données, démon et journaux sous `instances/<name>` (par exemple `mj -i dev daemon status`). Les commandes masquées de worker, de broker et daemon-run sont des interfaces d'implémentation internes et sont volontairement omises ici.

`--no-splash` (ou `MJ_NO_SPLASH`) désactive l'écran d'accueil au démarrage.

`mj acp` figure dans `mj --help`. C'est l'agent ACP qu'un programme démarre à la
place d'un harness de code ; il est documenté dans [Agent ACP](/fr/acp-agent/).

## Ouvrir une interface

| Commande | Rôle |
| --- | --- |
| `mj` | Ouvrir le tableau de bord du terminal ou s'y rattacher. |
| `mj --workspace <name>` | Ouvrir un espace de travail particulier. |
| `mj app` | Ouvrir l'[application de bureau](/fr/desktop/). Lorsqu'elle n'est pas installée, télécharger son programme d'installation pour cette version, le vérifier par rapport à la somme de contrôle de la version, puis l'ouvrir. |
| `mj workspaces` | Ouvrir le gestionnaire d'espaces de travail dans le tableau de bord. |
| `mj workspaces list [--json]` | Lister les espaces de travail sans terminal. |
| `mj workspaces create <name> [--json]` | Créer un espace de travail, ou sélectionner celui qui porte déjà ce nom. |
| `mj go [--setup] [--global-default] [--path <daemon-host-path> \| <folder>]` | Ouvrir le tableau de bord sur un dossier (par défaut : le répertoire courant) avec le compte et la cible mémorisés pour ce dossier. `--setup` modifie la configuration de ce dossier ; `--global-default` en fait aussi la configuration par défaut des nouveaux projets. |
| `mj simple [<folder>]` | Ouvrir la dernière session Simple en cours d'exécution du dossier, ou en démarrer une immédiatement avec l'agent activé par défaut, la cible locale `localhost` et une copie de travail isolée. Les commandes sont des combinaisons Ctrl directes, sans préfixe : Ctrl+B reste donc disponible pour tmux. |

`mj go --path` désigne un chemin de projet sur l'hôte du démon et entre en conflit avec l'argument de dossier.

Utilisez `prefix+q` pour vous détacher du tableau de bord sans arrêter le démon ni aucune session. L'[interface du terminal](/fr/terminal-surface/) documente ses touches ; la [visionneuse web](/fr/web-viewer/) couvre l'accès depuis un navigateur.

`mj simple` est volontairement plus restreint que `mj go` : il n'affiche pas
l'assistant de profil, de cible, de projet ni de relecture, ne choisit pas de
cible distante ou conteneur, et n'écrit pas sa recette fixe dans la
configuration `mj go` habituelle du dossier. En mode Simple, `ctrl+q` détache,
`ctrl+n` démarre une autre session, `ctrl+g` ouvre la liste des sessions et
`ctrl+f1` liste toutes les commandes. Ctrl+B n'est ni un préfixe ni une
commande de Mjolnir.

## Contrôle du démon

```text
mj daemon status
mj daemon stop [--force] [--suspend-sessions [--discard-untracked]]
mj daemon restart
mj daemon endpoint --json [--existing]
mj daemon afk on|off|status
mj daemon fence --to <destination> [--note <text>]
mj daemon unfence
```

- `status` affiche le PID du démon, sa version, son heure de démarrage, le nombre de clients connectés, l'état de la visionneuse et la décision de télémétrie (collecte et envoi, raisons de leur désactivation, chemin de la file et nombre d'événements en attente). Lorsque la visionneuse est prête, il affiche aussi l'URL et le code d'accès à six chiffres ; sinon, il indique l'état désactivé, en cours de démarrage, arrêté ou en erreur.
- `stop` arrête proprement le démon contrôleur. Les workers détachés continuent de s'exécuter.
- `endpoint --json` affiche les identifiants de contrôle locaux ; `--existing` refuse de démarrer un démon. `afk` définit ou indique l'absence de l'opérateur. `fence` arrête le démon et marque le stockage de cette instance comme déplacé ; `unfence` efface cette marque sans démarrer le démon.
- `stop --force` traite le cas d'un démon qui ne répond pas ; lorsque le démon s'exécute dans un conteneur, forcer l'arrêt arrête aussi les workers de ce conteneur. `--suspend-sessions` suspend d'abord les sessions actives, et `--discard-untracked` autorise l'abandon de leur état non suivi.
- `restart` remplace proprement le démon par le build Mjolnir installé et se reconnecte aux workers existants. Il refuse lorsque le build du démon en cours d'exécution est plus récent que le sien ; pour revenir à un build plus ancien, exécutez d'abord `mj daemon stop`.

## Hôtes et images

```text
mj hosts [--host <name>] [--json]
mj image base --base <digest-ref> --platform <platform> [--user <user>] [--workdir <path>]
mj image build [--path <path>] [--bundle <id>] [--target <id>] [--name <name>] [--print]
mj image status [--path <path>] [--bundle <id>] [--target <id>]
```

`hosts` affiche les relevés de capacité du démon, éventuellement filtrés par hôte ou par cible. `image base` affiche un Containerfile ; `build` construit, pousse et assigne une image de projet (`--print` se contente d'afficher la recette), et `status` compare les images publiées avec la recette actuelle.

## Hôtes EC2 et migration du stockage

```text
mj ec2 create <instance-type> --cpus <n> --memory-gib <gib> --region <region>
mj ec2 list [--region <region>] [--aws-profile <profile>] [--json]
mj ec2 destroy <host> [--region <region>] [--aws-profile <profile>] [--force]
mj ec2 tune <host>
mj migrate <destination> [--dry-run]
```

EC2 create provisionne un hôte géré ; `--spot` demande un hôte Spot ponctuel, et `--spot-max-price <USD/h>` définit éventuellement un prix maximal. Sans maximum, le prix On-Demand sert de plafond. Les refus de capacité Spot passent au type et à la zone suivants dans l'ordre de préférence ; un prix maximal inférieur au prix Spot arrête la recherche, car AWS garde cette demande ouverte. Les hôtes Spot ne peuvent être ni arrêtés ni démarrés ; AWS peut les récupérer avec un préavis d'environ deux minutes, au mieux, et un surveillant IMDSv2 envoie le point de contrôle à chaud et, si activée, la copie keep S3. `--auto-replace` avec `--spot` provisionne aussi un remplacement et reprend les sessions interrompues. List affiche les hôtes gérés et les opérations inachevées, destroy en résilie un et supprime ses ressources, et tune réapplique le réglage de l'hôte. Create accepte aussi `--type` et `--zone` ; exécutez `mj ec2 create --help` pour la liste complète de ses options. `migrate` déplace le stockage de l'instance vers une destination SSH ; `--dry-run` inspecte sans modifier les hôtes.

`--keep-s3` active la synchronisation S3 de `.mj/keep` sur les cibles EC2 non Spot (elle est activée par défaut sur Spot). `--keep-bucket s3://bucket[/prefix]` choisit un bucket et un préfixe ; `--keep-bucket off` désactive la synchronisation. Reprendre après la perte de l’hôte restaure et vérifie les fichiers enregistrés avant le démarrage du worker. Voir [contenu du point de contrôle et récupération S3](/fr/durability/#fichiers-temporaires-et-récupération-ec2-s3).

## Diagnostiquer l'installation

```text
mj doctor
mj doctor --json
mj doctor --smoke
mj doctor instructions --platform linux
mj doctor instructions --platform macos
```

Doctor vérifie la compatibilité de la configuration, l'authentification des harness, les binaires des workers, les environnements d'exécution de conteneurs, les cibles SSH, les prérequis AWS et la prise en charge d'Apple container. Les résultats sont classés comme prêts, avertissements, corrigeables ou non pris en charge.

`doctor instructions` affiche les étapes de préparation d'un hôte Linux ou macOS. Les skills d'agent existants peuvent toujours utiliser `mj setup instructions`.

`--json` produit un tableau lisible par machine. `--smoke` ajoute de vraies sondes jetables de téléchargement et d'exécution là où une cible les prend en charge ; exécutez-le après avoir résolu les vérifications corrigeables ordinaires, car il peut télécharger une image et provisionner des ressources de courte durée.

## Mettre à jour Mjolnir

```text
mj update
mj update --json
```

Installe sans demander la dernière version du canal depuis lequel ce `mj` a été installé : la même mise à niveau proposée au démarrage. Rien n'est redémarré ; la prochaine commande `mj` qui se connecte remplace le démon en cours. `--json` affiche un objet JSON décrivant le résultat. Voir [Maintenir Mjolnir à jour](/fr/install/).

## Authentifier un profil

```text
mj login
mj login --profile <profile-id>
mj login --profile <profile-id> --method <acp-method-id>
mj login --profile <profile-id> --cli
mj login --profile <claude-profile> --setup-token
```

Le profil ne peut être omis que lorsqu'un seul profil est configuré. Mjolnir
installe ou réutilise le même harness épinglé qu'une session, le démarre en tant
qu'agent ACP et lui demande quelles méthodes d'authentification il annonce. Il
exécute ensuite la commande d'une méthode `terminal`, utilise une action de
terminal connue pour un pont qui n'en décrit une qu'en texte (OpenCode), ou
mène à bien une méthode d'agent via le `authenticate` d'ACP (Codex). Utilisez
`--method` pour choisir lorsque plusieurs méthodes sont proposées, ou `--cli`
pour ignorer ACP et exécuter la commande du harness trouvée dans le `PATH`,
exactement comme le faisaient les versions précédentes. Si le harness
n'annonce aucune connexion ACP, Mjolnir se rabat aussi sur cette connexion en
ligne de commande. Un profil qui pointe vers votre propre répertoire personnel
OpenCode ou Muse se connecte via cette CLI installée, de sorte que le binaire
épinglé ne s'exécute jamais sur une base de données de connexion qui ne lui
appartient pas. Le même parcours est disponible depuis le tableau de bord :
Paramètres → Profils d'agent, sélectionnez un profil, puis **Se connecter**. Un
profil qui s'authentifie avec une clé d'API, comme un profil DSH ou un profil
Codex avec un fournisseur personnalisé, n'a pas de connexion, et `mj login` le
refuse. Les contrôleurs Windows natifs passent par la connexion en CLI ; la
connexion ACP est disponible sous Unix (y compris WSL). `--setup-token` est
réservé à Claude : il émet et enregistre un jeton d'abonnement à longue durée
de vie, afin que les conteneurs n'entrent pas en concurrence avec le contrôleur
pour un jeton d'actualisation OAuth qui change à chaque renouvellement.

Consultez [profils et harness](/fr/profiles/) pour les répertoires personnels, la gestion des identifiants et les limites des environnements d'exécution.

## Jeton de GitHub App

```text
mj github-token --owner <login>
mj github-token --repo <owner>/<repository> [--repo <owner>/<repository> ...]
```

Affiche un jeton d'installation actuellement valide pour la GitHub App
configurée. Le démon détient le cache partagé des jetons ; cette commande n'a
pas besoin de la clé privée sur l'hôte de l'appelant. `--owner` renvoie un
jeton valable pour toute l'installation. Une ou plusieurs options `--repo`
découvrent une installation et limitent le jeton à ces dépôts ; tous les dépôts
choisis doivent appartenir à la même installation. La commande échoue
clairement lorsqu'aucune GitHub App n'est configurée. Traitez sa sortie comme
un secret. Consultez [Identifiants de la GitHub App](/fr/github-app/) pour la
configuration et l'utilisation en CI.

## Importer une session native

```text
mj import <harness> (--session <uuid> | --latest) [options]
```

`<harness>` vaut `claude`, `codex`, `kimi`, `grok`, `muse`, `opencode`, `dsh`
ou `antigravity`. OpenCode importe les sessions depuis sa base de données
SQLite, et DSH importe les enregistrements de session de dsh-acp.

| Option | Signification |
| --- | --- |
| `--session <uuid>` | Importer une session native par son ID de harness. Incompatible avec `--latest`. |
| `--latest` | Importer la session native modifiée le plus récemment. |
| `--profile <id>` | Profil dont le répertoire personnel contient la session. Nécessaire seulement lorsque plusieurs profils activés exécutent ce harness. |
| `--bundle <id>` | Associer un bundle de dépôts configuré existant. |
| `--title <text>` | Définir le titre affiché dans le tableau de bord. |
| `--allow-dirty` | Continuer lorsque les copies de travail Git sources ont des modifications non commitées. |
| `--allow-dirty-local` | Alias de compatibilité de `--allow-dirty`. |
| `--allow-omitted-non-git` | Reconnaître que les répertoires non Git ou temporaires modifiés seront omis. |
| `--review <off\|push>` | Définir le mode de relecture de la session importée, en remplaçant les relecteurs globaux. |
| `--reviewer MODEL[:EFFORT]` | Ajouter un choix de relecteur ; à répéter jusqu'à trois fois. Le dernier deux-points ne sépare un effort que pour `minimal`, `low`, `medium`, `high`, `xhigh` ou `max` (par exemple, `x:0:high` utilise le modèle `x:0` et l'effort `high`). Un deux-points final signifie qu'il n'y a pas d'effort et ce deux-points est retiré : `foo:high:` choisit donc le modèle `foo:high`. Les autres suffixes, comme `:free` ou `:latest`, restent partie intégrante de l'ID du modèle. |
| `--workspace <name>` | Espace de travail dans lequel placer la session importée. Nécessaire lorsque l'instance compte plus d'un espace de travail. |

L'import laisse inchangées la copie de travail source et la transcription source du harness. La session importée démarre à l'état suspendu et est accessible via `prefix+g`.

Exemples :

```sh
mj import codex --latest --bundle product
mj import claude --session 018f2d00-0000-7000-8000-000000000000 \
  --bundle product --title "Finish migration"
```

## Déplacer une session active

```text
mj move --session <id> [--target <target-id>] [--profile <profile-id>]
        [--cpus <n> --memory-gib <gib>] [--clear-resources]
        [--queue discard|start] [--yes] [--json]
        [--dry-run] [--discard-untracked] [--abort-operation] [--skip <path>]...
        [--subagents native|mjolnir|none] [--orchestrators]
        [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
        [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
        [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
mj move-sources --session <id> [--cleanup <operation-id> --yes]
```

Le déplacement conserve la session logique, l'espace de travail, la
transcription et l'état récupérable des dépôts tout en reconstruisant son
environnement d'exécution. Au moins l'un des éléments `--target`, `--profile`
ou la taille du conteneur est obligatoire ; un sélecteur omis conserve sa valeur
actuelle. La destination doit satisfaire les mêmes vérifications de
compatibilité que la reprise.
Un déplacement d'un harness à un autre crée une note de passation de taille
limitée tirée de la transcription, plutôt que de copier l'état de processus
privé du harness.

Une suspension, ainsi qu'un déplacement qui reconstruit l'environnement, ne
conservent que l'état Git : branches, étiquettes, stashes, commits,
modifications indexées et non indexées des fichiers suivis, et arbres de
travail liés à l'intérieur de la copie de travail. Les fichiers non suivis sont
perdus, sauf s'ils ont d'abord fait l'objet d'un `git add`. Les fichiers
ignorés par Git ne sont jamais conservés. `$MJ_KEEP_DIR`
(`.mj/keep/<session-id>/` dans la copie de travail) accompagne un déplacement
vers une autre machine et n'est pas enregistré lorsque la session est
suspendue. Un déplacement sur place conserve l'environnement : les fichiers
restent donc sur le disque. Suspendre une copie de travail sans isolation
laisse elle aussi cette copie de travail sur le disque.

Par défaut, le déplacement reprend le dimensionnement des ressources et les
répertoires attachés de la source. Les répertoires attachés restent partie
intégrante de la sélection fixe de l'espace de travail, et `--clear-resources`
abandonne le dimensionnement hérité au lieu de le conserver.

La taille d'un conteneur de destination provient, dans l'ordre : de
`--cpus N --memory-gib G` (les deux sont obligatoires ensemble), de la taille de la
source, ou de la taille mémorisée pour l'hôte de destination, et à défaut des
mêmes 4 CPU et 8 GiB que ceux dont part `mj new`. Une source sans taille — une
session bare déplacée dans un conteneur — obtient donc un conteneur
dimensionné sans aucune option, et `--clear-resources` vers une destination
conteneur signifie cette même valeur par défaut. La confirmation affiche la
taille de destination : une taille choisie par le déplacement est donc lisible
avant son exécution. Un hôte fixe (bare) conserve ses propres CPU et mémoire :
les options de taille y sont donc refusées, et c'est `--clear-resources` qui
permet à une session dimensionnée d'y être déplacée.

Les options de taille constituent à elles seules un déplacement :
`mj move --session <id> --cpus 8 --memory-gib 16` redimensionne le conteneur
sur la cible que la session désigne déjà, sans avoir à nommer de nouveau un
profil ou une cible.

`--subagents native` passe à la délégation du harness ; `--subagents mjolnir`
utilise les choix globaux de tâche de `[subagents.straightforward]` et, s'il est
configuré, de `[subagents.subtle]`, ou bien fournissez un remplacement propre à
la session pour l'un ou l'autre type.
`--subagent-straightforward M` et `--subagent-subtle M` remplacent
indépendamment, pour cette session, le choix de tâche correspondant ; chaque
type non précisé utilise son choix global. L'un ou l'autre remplacement
implique Mjolnir. L'option `--subagent-*-effort` correspondante nécessite son
option de modèle. Une politique omise conserve le remplacement de la session.
`--subagents none` supprime entièrement les outils de délégation ; toutes les
sessions l'acceptent. Une nouvelle tentative d'un déplacement scellé conserve
la politique enregistrée ; une autre politique explicite est refusée.

Lorsque `[subagents].oracle` est configuré, toutes les sessions qui possèdent un
espace de travail reçoivent automatiquement l'oracle en lecture seule,
indépendamment de leur politique de délégation. `--subagent-oracle M` remplace
le modèle de l'oracle pour cette session. `--subagent-oracle-effort` nécessite
`--subagent-oracle`, et `adaptive` n'est pas valide.

Une session qui travaille dans une copie de travail bare sur un hôte SSH ne
peut pas être déplacée vers une autre machine. Son arbre de travail est la
copie de travail elle-même : `--target` est donc refusé avec
`this session's working tree lives on <host>; resume it there`. Une telle
session peut changer de profil sur place, ou être déplacée vers une autre
cible bare du même hôte ; ce déplacement est le même changement de profil sur
place, qui conserve la copie de travail et ne transfère aucun fichier. Pour
continuer ailleurs, faites un push de sa branche et démarrez une nouvelle
session à partir de cette branche. La même règle s'applique à
`mj resume --target`.

Lorsque le déplacement reconstruit l'environnement sur une autre cible, il
transfère ce snapshot Git relatif à l'origine et `$MJ_KEEP_DIR` directement
de la source à la destination (en transitant par le démon seulement lorsque les
deux machines ne peuvent pas se joindre, sans écrire le snapshot sur le disque
du démon). Les fichiers non suivis et les fichiers ignorés par Git ne sont pas
copiés. Ces options contrôlent les déplacements entre cibles :

- `--dry-run` inspecte l'espace de travail, indique le chemin du transfert et
  affiche les éventuels fichiers non suivis, opérations Git en cours ou tailles
  de `$MJ_KEEP_DIR`, sans rien déplacer.
- `--discard-untracked` consent à l'abandon des fichiers non suivis lors du
  déplacement d'une copie de travail gérée.
- `--abort-operation` permet de poursuivre le déplacement si une opération
  Git est en cours (merge, rebase, cherry-pick, revert, `am` ou bisect).
  L'opération n'est pas conservée. Les modifications non commitées des
  fichiers suivis sont enregistrées et les conflits sont traités comme des
  modifications ordinaires.
- `--skip <path>` exclut du transfert un chemin situé dans `$MJ_KEEP_DIR`.
  Répétez-la pour chaque chemin. Les chemins exclus sont supprimés lorsqu'une
  source gérée est retirée, et restent sur le disque dans une copie de travail
  sans isolation.

Les anciennes sources de déplacement conservées par des versions précédentes
restent consultables via `mj move-sources --session <id>` (JSON). Pour en
supprimer une, passez son ID d'opération sous la forme
`--cleanup <operation-id>` et confirmez avec `--yes` ; `--cleanup` sans
`--yes` est refusé.

Un appel interactif prépare la destination et demande une confirmation.
`--yes` confirme l'interruption pour un usage sans surveillance, mais ne
choisit pas quoi faire du travail en file d'attente. Si des commandes sont en
attente, un usage sans surveillance doit passer `--queue discard` ou
`--queue start` ; discard n'est la valeur par défaut que dans une confirmation
interactive. Avec `start`, les commandes sont acceptées dans leur ordre
d'origine une fois la destination prête. Le prompt actif interrompu n'est
jamais rejoué.

La sortie lisible indique l'ID de l'opération et la progression des phases.
`--json` supprime la progression sur stdout et émet un seul objet final
contenant l'ID de l'opération, l'ID de la session, le profil et la cible
résolus, le résultat et les éventuelles indications de récupération. Les échecs
renvoient un statut non nul. Ctrl-C demande l'annulation au démon ; déconnecter
un client n'annule pas un déplacement détaché.

## Mettre à niveau le conteneur d'une session

```text
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

La première commande affiche un aperçu de l'image actuelle inspectée, de la
cible choisie et de l'avertissement sur ce qui sera conservé. La
reconnaissance met en file d'attente une demande durable ; le travail accepté
se termine avant que le remplacement commence. Les montages de l'espace de
travail et du cache de compilation sont conservés. Les fichiers de la couche
accessible en écriture, y compris les paquets installés manuellement, peuvent
être perdus. Un point de contrôle ne conserve pas l'environnement entier. Les
demandes en attente survivent au remplacement du démon et peuvent être annulées
avant que le remplacement commence. Les dispositions de stockage non prises en
charge échouent avant l'arrêt du worker. L'action ordinaire **Redémarrer
l'agent** conserve le conteneur existant et son système de fichiers.

## Récupérer des ressources non suivies

```text
mj recover scan [--json] [--all-instances]
mj recover adopt --session <id> --target <id> [--resource <name>] [--profile <id>] [--bundle <id>] [--all-instances]
mj recover destroy --session <id> --target <id> [--resource <name>] --confirm <id> [--all-instances]
```

- `scan` liste les workers gérés par Mjolnir qui existent sur une cible mais sont absents de l'état du contrôleur. Par défaut, il ne liste que les workers créés par cette instance de Mjolnir (le nom passé à `--instance`, ou une empreinte du répertoire de données). `--all-instances` liste aussi les workers créés par d'autres instances et ceux de builds plus anciens qui ne portent aucune marque d'instance ; la sortie simple indique quelle instance a créé chacun d'eux.
- `adopt` sonde un worker et le réintègre dans l'état. `--profile` et `--bundle` ne sont nécessaires que pour les anciens workers current-v1 créés avant l'enregistrement des marqueurs de propriété. Adopter un worker d'une autre instance ou d'une instance inconnue nécessite `--all-instances`.
- `destroy` supprime une ressource gérée non suivie. `--confirm` doit répéter l'ID exact de la session pour rendre une suppression accidentelle plus difficile, et un worker d'une autre instance ou d'une instance inconnue est refusé sans `--all-instances`.
- `--resource` prend le nom indiqué dans la dernière colonne de `scan`. `destroy` a besoin de cette option pour supprimer un conteneur ou une instance EC2. Seul un worker exécuté sur un hôte SSH bare, sans conteneur ni instance EC2, est détruit sans cette option. Sans `--resource`, `destroy` ne change rien et affiche la commande complète pour chaque conteneur ou instance qu'il pourrait supprimer, ce qui empêche qu'une liste obsolète de `scan` entraîne la suppression d'une ressource que vous n'avez pas désignée. `adopt` a besoin de `--resource` lorsqu'une session a plusieurs conteneurs ou instances EC2 sur la cible, par exemple après un déplacement interrompu, ou lorsque la seule ressource a été ou a pu être créée via une autre cible. Dans ces cas, sans cette option, `adopt` s'arrête, liste les noms et ne change rien. `adopt` vérifie ce qui existe au moment de son exécution : si `scan` a listé deux ressources et que l'une a disparu depuis, `adopt` sans `--resource` agit sur l'autre, donc précisez celle que vous voulez. `--resource` vous permet aussi d'agir sur un worker via une cible autre que celle sous laquelle `scan` le liste.

Examinez la sortie de `scan` avant d'adopter ou de détruire quoi que ce soit. Consultez [la récupération des sessions](/fr/sessions/#récupérer-un-worker-orphelin) et [la durabilité](/fr/durability/) pour les garanties qui l'entourent.

## Piloter une session depuis un autre agent

```text
mj workspaces list [--json]
mj workspaces create <name> [--json]
mj new (--workspace <name> | --workspace-id <id>) [--profile <id>] [--target <id>] [--bundle <id>]
       [--project-directory <path>] [--at <sha> [--no-later-history]]
       [--branch <name>] [--base <revision>]
       [--title <text>]
       [--model <name>] [--effort <name>] [--subagents native|mjolnir|none] [--orchestrators]
       [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
       [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
       [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
       [--review <off|push>] [--reviewer MODEL[:EFFORT]]...
       [--ignore-notifications]
       [--no-project-memory] [--no-github-events] [--no-github-credentials] [--cpus <count>] [--memory-gib <GiB>]
       [--prompt-file <path>] [<prompt>|-] [--json]
mj prompt --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>]
          [--timeout <seconds>] [--return-on-input] [--json]
mj event --session <id> [--key <key>] [--wake] <text>
mj clear-queue --session <id> [--command-id <id>] [--json]
mj notices --session <id> [--json]
mj trace --session <id> [--json]
mj message --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>] [--json]
mj wait --session <id> [--turn <turn-id>] [--timeout <seconds>] [--return-on-input] [--json]
mj transcript --session <id> [--after-seq <seq>] [--limit <count>]
             [--role <role>]... [--finished-only] [--json]
mj diff --session <id> [--base <revision>] [--json] [<path>...]
mj export --session <id> [--kind patch|branch|bundle] [--branch <name>]
           [--out <path>] [--json]
mj fetch --session <id> --path <path> [--stdout | --ls] [--json]
mj sessions [--session <id>] [--all] [--workspace <name>] [--target <id>] [--host <name>] [--json]
mj suspend --session <id> [--discard-untracked] [--abort-operation]
           [--history-only] [--fix-blockers] [--without-checkpoint] [--dry-run] [--yes] [--json]
mj restart --session <id> [--json]
mj purge-untracked (--session <id> | --all) [--dry-run] [--json]
mj destroy --session <id> [--json]
mj resume (--session <id> | --history <history-id>)
          [--profile <id>] [--target <id>] [--workspace-id <id>] [--workspace <name>]
          [--queue start|discard] [--json]
mj interrupt-turn --session <id> [--json]
mj review start --session <id> [--json]
mj review status --session <id> [--json]
mj review show --session <id> [--review <id>] [--json]
mj stop-task --session <id> (<task-id> | --all) [--json]
mj api-info [--json]
mj api-token
mj events [--session <id>] [--workspace-id <id>] [--workspace <name>] [--after-seq <seq>]
mj usage --session <id> [--after-seq <seq>] [--limit <count>] [--json]
mj put-file --session <id> --path <workspace-relative path> [--overwrite] [--json] <source>|-
mj elicitations --session <id> [--json]
mj respond --session <id> --elicitation <id> [<response JSON>|-] [--response-file <path>]
mj models [--profile <id>] [--model <name> | --unrestricted] [--with-disabled] [--json]
mj quota [--profile <id>] [--refresh] [--with-disabled] [--json]
mj set-config --session <id> [--key <key> --value <value>] [--json]
mj mcp add <name> [--env KEY=VALUE]... [--env-from-env KEY[=SOURCE]]...
         [--env-from-secret KEY[=SECRET]]... -- <command> [args]...
mj mcp list [--json]
mj mcp remove <name>
mj ui pane (sessions | targets | profiles) (minimized | standard | maximized) [--json]
mj ui show <session-id> [--right | --below] [--json]
mj ui settings <path>=<value>... [--json]
```

`mj sessions` affiche pour chaque session son ID, son STATE et son TITLE, puis une ligne en retrait avec sa cible, son hôte et son profil. L'hôte est la machine vers laquelle pointe actuellement la cible de la session. `--target <id>` ne liste que les sessions de cette cible, et `--host <name>` que les sessions de cette machine ; les deux utilisent les noms qu'affiche `mj hosts`. Une flotte d'instances EC2 apparaît comme un seul hôte : sélectionnez donc les sessions d'une flotte avec `--target`. Un nom que `mj hosts` ne liste pas échoue en indiquant les noms connus au lieu d'afficher une liste vide.

`mj trace --session <id>` utilise l'ID complet de session fourni par `mj sessions` pour afficher une chronologie UTC finie des événements conservés dans la base de données, de la transcription (outils compris), des avis, des journaux de diagnostic locaux correspondants et du journal du worker local lorsqu'il est disponible. Les entrées de transcription apparaissent à leur heure de création avec leur état final ou le plus récent. Les journaux locaux du worker, y compris les anciens fichiers, sont lus tels quels, avec un enregistrement sans horodatage par ligne dans l'ordre du fichier. Ils apparaissent en premier, avec `-` en texte ou sans champ `time` en JSON. La commande lit l'instance locale sans démarrer le démon et ne récupère pas les journaux distants. La sortie texte donne un aperçu du contenu. `--json` émet un objet JSON par ligne avec le contenu complet des transcriptions conservées et `detail_error` pour les détails indisponibles. Les journaux partagés doivent commencer par `# mj-log-v2` et contenir les ID de session exacts fournis par leur rédacteur. La commande ignore les anciens fichiers partagés et affiche un avertissement sur la sortie d'erreur standard s'ils mentionnent l'ID demandé. Les résumés de perte des journaux partagés produisent aussi des avertissements sur la sortie d'erreur standard. La sortie peut contenir des informations privées. Examinez-la avant de la partager.

Si le worker redémarre pendant la lecture, des lignes peuvent se répéter, manquer ou mêler les sorties de deux exécutions. Si `mj trace` détecte une rotation des journaux, la commande affiche un avertissement et omet les journaux du worker. Relancez la commande après le redémarrage pour actualiser la trace.

`mj new --at <sha>` démarre l'espace de travail extrait à cet ID de commit
complet dans le dépôt principal du bundle, avant le premier prompt. Il
nécessite `--bundle`. Avec `--at`, `--branch <name>` crée cette nouvelle
branche au commit ; sans `--branch`, HEAD est détaché. Sans `--at`,
`--branch <name>` choisit une branche existante à extraire dans un nouveau
clone isolé ; sinon, le clone démarre sur la branche par défaut du dépôt
distant. `--base <revision>` enregistre la base de comparaison de `mj diff`
lorsqu'elle ne doit pas être `--at` ; sa valeur par défaut est `--at` et elle
ne déplace pas la copie de travail. Un clone local résout la base dans le dépôt
source, tandis qu'un clone réseau la résout à partir de l'historique Git
récupéré. Une base ne peut pas être combinée avec une session qui s'exécute
directement dans le répertoire choisi.

`mj new --at <sha> --no-later-history` donne à l'espace de travail
l'historique complet jusqu'à ce commit et au commit `--base`, et rien de
postérieur. Utilisez-le lorsque l'agent ne doit pas voir ce qui s'est passé
après un commit, par exemple pour relire une pull request telle qu'elle était.
Consultez [Démarrer sans l'historique ultérieur](/fr/api-reference/#démarrer-sans-lhistorique-ultérieur)
pour ce que contient l'espace de travail et ce que l'agent peut encore
atteindre. `--base` doit alors être un ID de commit complet et le bundle doit
compter un seul dépôt. `mj resume` et `mj move` conservent la limite : l'espace
de travail ne récupère que cet historique et le travail propre de la session.

```text
mj new --workspace eval --bundle product --target builder \
  --at 0123456789abcdef0123456789abcdef01234567 --no-later-history \
  --base 89abcdef0123456789abcdef0123456789abcdef --branch review/pr-670
```

- `mj new` sans `--profile` ou `--target` utilise la valeur par défaut
  enregistrée pour l'élément manquant (la paire que `GET /api/v1/options`
  indique comme `default`). `mj new` ne modifie jamais cette valeur par défaut,
  le choix de sous-agent mémorisé, ni ce que présélectionne le prochain
  formulaire de nouvelle session du tableau de bord. Seuls les lancements
  interactifs (le tableau de bord, `mj go`, `mj simple` et le formulaire web ou
  du téléphone) le font.
- `mj new` envoie par défaut les notifications de la session. Passez
  `--ignore-notifications` pour supprimer les notifications de cette session.
- `mj new --model <name>` choisit le profil activé et utilisable qui propose
  exactement ce modèle avec la plus grande marge de quota par rapport à ses
  heures de réinitialisation, puis démarre la session sur ce profil. Il entre
  en conflit avec `--profile` ; le profil par défaut enregistré départage les
  égalités de quota. Si `--effort` est fourni, le profil choisi doit proposer
  exactement cet effort pour le modèle, sinon la demande échoue.
- `mj new --subagents native|mjolnir|none` choisit la délégation. Lorsqu'elle
  est omise, Mjolnir est la valeur par défaut. Si la délégation Mjolnir n'est
  pas configurée ou est indisponible, la session utilise `native` sur les
  harness dotés d'une délégation native et `none` sur Antigravity, avec un avis
  sur stderr. Un `--subagents mjolnir` explicite ou `--orchestrators` exige que
  la délégation Mjolnir soit disponible.
  Un profil Antigravity nommé refuse un choix `native` explicite.
  Tous les profils acceptent `none`, qui désactive la délégation.
  La délégation Mjolnir prend en charge les parents Claude, Codex, DSH,
  OpenCode et Antigravity, et nécessite un choix dans
  `[subagents.straightforward]` ou un remplacement propre à la session. Le
  choix délicat est facultatif. Configurez les choix globaux dans config.toml
  ou dans Paramètres → Sous-agents du TUI.
  `--subagent-straightforward M` et `--subagent-subtle M` ne remplacent que le
  type de tâche qu'ils nomment ; un type non précisé utilise son choix global.
  L'un ou l'autre implique `--subagents mjolnir` et ne peut pas être combiné
  avec `native` ou `none`. Chaque option d'effort nécessite l'option de modèle
  correspondante ; un effort omis utilise la valeur par défaut du harness et
  `adaptive` n'est pas valide. Les options retirées `--subagent-model` et
  `--subagent-effort` échouent en indiquant d'utiliser les quatre options par
  type. `single-model` et `all-models` restent refusés.
  Lorsque les deux types sont configurés, chaque lancement choisit
  `straightforward` ou `subtle`. Lorsque seul le type simple est configuré,
  l'outil de lancement omet le champ de type de tâche et chaque enfant utilise
  le choix simple. Consultez les
  [types de tâche des sous-agents](/fr/profiles/) pour savoir comment les
  parents répartissent le travail.
  Mjolnir choisit selon le quota un profil activé qui propose son modèle et son
  effort.
- Lorsque `[subagents].oracle` est configuré, toutes les sessions qui possèdent
  un espace de travail reçoivent automatiquement le conseiller en lecture seule
  accessible par `ask_oracle`, quels que soient la politique de délégation ou le
  harness. `--subagent-oracle M` remplace son modèle pour cette session ;
  `--subagent-oracle-effort` le nécessite, et `adaptive` n'est pas valide.
- `mj new --review off|push` définit le mode de relecture de la session, en
  remplaçant `[review]`. `mj import <harness>` accepte la même option pour la
  session qu'il adopte. Répétez `--reviewer MODEL[:EFFORT]` jusqu'à trois fois
  pour choisir les relecteurs. Consultez les
  [paramètres par session](/fr/turn-review/#paramètres-par-session). Une liste
  globale de relecteurs vide signifie aucun relecteur ; choisissez des lignes
  ou appuyez sur **Configurer automatiquement** dans Paramètres → Relecture de
  code.
- `mj new --no-project-memory` démarre la session sans mémoire de projet : rien
  de la mémoire de projet de l'espace de travail n'est placé dans le contexte
  de démarrage de l'agent, et aucun répertoire de mémoire n'est proposé au
  harness pour y écrire. Ses sous-agents n'en reçoivent pas non plus.
  Utilisez-la lorsqu'une session ne doit voir que sa copie de travail et son
  prompt, comme dans une exécution d'évaluation. Sans cette option, la session
  charge la mémoire de projet de l'espace de travail comme auparavant.
  Consultez [la mémoire de projet](/fr/workspaces-bundles/#ce-que-voit-lagent).
- `mj new --no-github-events` empêche l'observateur GitHub d'enregistrer la
  session comme destinataire des événements. Ses sous-agents héritent de
  l'option. C'est le seul effet de cette option. `[github.watch] enabled`
  contrôle la production des événements GitHub indépendamment de `[jev]`.
- Sur une cible conteneur, `mj new` donne à la session la même limite de CPU et
  de mémoire que celle que choisissent le tableau de bord et la visionneuse
  web : la taille choisie en dernier pour cet hôte, et à défaut 4 CPU et
  8 GiB. Les nouveaux conteneurs ont besoin d'au moins 2 CPU et 4 GiB. Une
  surallocation de CPU produit un avertissement sur stderr et le lancement se
  poursuit. Une surallocation de RAM se poursuit aussi avec un avertissement
  pour Docker et Podman, y compris sous macOS. Seules les cibles Apple
  `container` refusent la surallocation de RAM, car leurs VM ne rendent pas la
  mémoire libérée à macOS. La reprise et le déplacement partagent cette
  politique. `--cpus <count>` et `--memory-gib <GiB>` remplacent l'une ou
  l'autre valeur. Les autres cibles refusent ces deux options.
- `--return-on-input` fait revenir `mj prompt` et `mj wait` dès que l'agent
  demande une saisie structurée, avec le résultat `input_required`. Répondez
  avec `mj elicitations` et `mj respond`, puis attendez de nouveau.
- Par défaut, `mj transcript` omet les entrées `tool` et `terminal`. Répétez
  `--role` pour choisir plusieurs types d'entrée parmi `user`, `agent`,
  `thought`, `tool`, `terminal`, `plan`, `plan_proposal` et `system`. Pour
  inclure tous les types, listez les huit rôles ; il n'existe pas d'option
  `--all-roles`. `--finished-only` sélectionne les messages d'agent clos et ne
  peut être combiné qu'avec `--role agent` ; il implique le rôle `agent`
  lorsqu'aucun rôle n'est indiqué.
- `mj events` affiche les événements durables des sessions en JSON délimité
  par lignes, en suivant les nouveaux événements jusqu'à ce que vous
  l'arrêtiez. `--after-seq` rejoue d'abord à partir de cette séquence.
- `mj usage` lit l'utilisation de jetons enregistrée pour une session.
- `mj put-file` envoie un fichier, ou l'entrée standard avec `-`, dans
  l'espace de travail d'une session inactive. Il refuse de remplacer un
  fichier sauf si vous passez `--overwrite`.
- `mj fetch` copie un fichier, ou un répertoire sous forme d'archive zip,
  depuis la cible d'une session vers cette machine et affiche l'endroit où il
  a été déposé. Voir plus bas.
- `mj models` liste les modèles et les efforts que propose un profil, après la
  liste d'autorisation `models` du profil ; `--unrestricted` liste tout ce
  qu'annonce le harness. Sans `--profile`, il agrège tous les profils activés :
  une ligne par modèle, normalisée d'un fournisseur à l'autre, qui nomme les
  profils qui le proposent ; `--with-disabled` inclut les profils désactivés
  dans l'agrégat.
  Les profils facturés à l'usage
  incluent les tarifs connus par million de jetons ; les modes de facturation
  par abonnement et inconnus sont indiqués sans prix par jeton. Le JSON
  comprend un champ `billing` et un objet `price`, ou `null`, pour chaque
  modèle.
- `mj hosts [--host <name>] [--json]` affiche le dernier relevé, par le démon,
  du CPU, de la mémoire et du disque de chaque hôte : une ligne par hôte
  physique ou flotte EC2, avec les cibles qui le partagent. Exécutez-le avant
  de créer une session sur une machine chargée, ou depuis un script qui choisit
  une cible. `--host` accepte un hôte ou l'un des noms de ses cibles. Il lit le
  dernier échantillon du démon et ne contacte pas l'hôte lui-même : les
  chiffres du tableau de bord peuvent donc différer d'une actualisation.
- `mj quota` affiche le dernier relevé de quota du démon pour chaque profil
  activé, ou pour un seul avec `--profile` : le mode de facturation, chaque
  fenêtre signalée avec ce qui reste et sa réinitialisation, et l'ancienneté de
  la valeur récupérée. Un profil dont le quota ne peut pas être lu indique
  pourquoi. `--refresh` demande au démon de sonder de nouveau et attend le
  nouveau cycle avant d'afficher. `--with-disabled` inclut les profils
  désactivés, en demandant au démon une sonde ponctuelle pour ceux qui n'ont
  aucun relevé. Le JSON transporte le rapport complet de chaque profil
  pour les scripts qui ralentissent avant qu'un profil ne soit épuisé.
- `mj set-config` applique les paramètres de session réglables par
  l'utilisateur qu'annonce le harness, comme le modèle ou l'effort. La
  politique d'autorisations de la cible détient les paramètres d'autorisation ;
  utilisez le mode plan pour entrer dans Plan ou en sortir.
  Sans `--key` ni `--value`, il liste les paramètres que propose l'agent de la
  session, avec leurs choix.
- `mj mcp` ajoute, liste ou retire les serveurs MCP stdio que reçoit chaque
  session en plus de ceux de Mjolnir. `add` prend la commande et ses arguments
  après `--`, et `--env-from-secret KEY` conserve un identifiant dans
  `secrets.toml`. Les nouvelles sessions prennent automatiquement en compte une
  modification ; appliquez-la à une session en cours d'exécution avec
  `mj restart` ou à une session arrêtée avec `mj resume`. Un serveur doit être
  installé sur la cible de la session. Consultez
  [Serveurs MCP](/fr/profiles/#serveurs-mcp).
- `mj ui` modifie ce qu'affiche un tableau de bord ouvert, comme si vous aviez
  appuyé sur les touches : un agent à qui vous demandez d'« agrandir le volet
  Profils » ou de « couper la sonnerie » peut ainsi le faire pour vous. `pane`
  définit la taille d'un volet secondaire. `show` ouvre une session dans la
  conversation principale, ou dans un nouveau volet à sa droite ou en dessous.
  `settings` ouvre Paramètres sur la page de la première modification, avec
  toutes les modifications remplies mais non enregistrées : vérifiez-les et
  appuyez sur Enregistrer, ou appuyez sur Esc pour les abandonner. Les chemins
  sont les clés du fichier de configuration jointes par des points, comme
  `notify.bell=false`, `theme=dark` ou `advanced.auto_afk_minutes=30`. Une
  valeur qui se lit comme du JSON est utilisée comme JSON, toute autre comme du
  texte, et `null` efface un champ. La demande entière est d'abord vérifiée :
  un paramètre ou une valeur inconnus sont refusés avec la raison, et rien ne
  change. Si aucun tableau de bord n'est ouvert, la commande échoue et le
  signale. Une demande qui arrive pendant qu'une boîte de dialogue est ouverte
  attend la fermeture de la boîte de dialogue.

`mj diff` affiche un diffstat des fichiers suivis et une liste séparée des
fichiers non suivis. Passez un ou plusieurs chemins relatifs à la racine de la
copie de travail pour voir un patch unifié de ces fichiers suivis. Le patch
comprend les modifications commitées, indexées et non indexées. Utilisez `--`
avant un chemin qui commence par un tiret. Utilisez `mj fetch` pour lire les
fichiers non suivis.

La comparaison utilise la base de lancement enregistrée. Passez `--base` pour
comparer avec un autre commit ou une autre révision Git sans modifier la base
enregistrée. Une révision inconnue est refusée. `--json` inclut les ID de
commit résolus `base` et `head`. Un résumé comprend aussi les fichiers suivis
et leur nombre de lignes, jusqu'à 500 chemins non suivis, et le nombre total
de fichiers non suivis.

Lorsque `head_descends_from_base` vaut false, le HEAD de la session n'est plus
un descendant de la base : le diff comprend donc des modifications de
l'historique en plus du travail de la session. En mode texte, `mj diff` le
signale sur la sortie d'erreur standard.

Chaque session se trouve dans un espace de travail que listent le tableau de
bord et la visionneuse web : `mj new` a donc besoin de `--workspace <name>` (ou
de `--workspace-id <id>`). Sans cette option, `mj new` échoue, liste les
espaces de travail de l'instance avec leur nombre de sessions et indique
comment en créer un. Une instance neuve n'a aucun espace de travail. Exécutez
d'abord `mj workspaces create <name>`. Cette commande sélectionne l'espace de
travail lorsque le nom existe déjà : un script peut donc l'exécuter à chaque
fois :

```sh
mj workspaces create agents
mj new --workspace agents --project-directory . "Fix the failing test"
```

Le tableau de bord du terminal nomme toujours son premier espace de travail
d'après le répertoire dans lequel il a été démarré. Un stockage d'une version
antérieure qui contient des sessions créées sans espace de travail les liste
dans un espace de travail nommé `default`.

`mj sessions` liste par défaut les sessions de premier niveau. Ajoutez `--all`
pour inclure les sous-agents de Mjolnir.

Ces commandes exécutent une session Mjolnir en tant que sous-agent : `mj new`
la démarre avec un premier prompt et affiche son id, `mj wait` bloque jusqu'à
la fin du tour et affiche le résultat, le temps écoulé, le nombre d'appels
d'outil et le message final de l'agent, et `mj prompt` fait les deux pour le
prompt suivant. Un prompt provient de l'argument positionnel, de
`--prompt-file` ou de l'entrée standard lorsque l'argument est `-` ;
`mj message` reçoit son texte de la même façon.

Chaque commande a un seul comportement : `mj prompt` attend toujours, et
`mj message` n'attend jamais.

`mj prompt --session <id> <text>` envoie le texte comme votre prompt et attend
la fin de ce tour. Avant d'attendre, il affiche `turn N` sur la sortie d'erreur
standard : si l'attente est interrompue, vous pouvez la poursuivre avec
`mj wait --session <id> --turn N`. Avec `--json`, la sortie standard ne
contient que le résultat de l'attente. `--command-id <id>` permet de réessayer
l'envoi sans risque : après une réponse ambiguë, exécutez la même commande avec
le même ID et vous obtenez le même tour, pas un second prompt. L'option retirée
`--wait` est toujours acceptée et ne change rien. Comme un prompt envoyé de
cette façon se lit exactement comme le vôtre, `mj prompt` refuse de s'exécuter
à l'intérieur d'une session (lorsque `MJ_SESSION_ID` est défini) ; un agent
envoie avec `mj message` puis enchaîne avec `mj wait`.

`mj message --session <id> <text>` envoie et rend la main. Depuis votre propre
shell (`MJ_SESSION_ID` non défini), il soumet le texte comme votre prompt,
exactement comme `mj prompt` : la session démarre un tour avec ce texte,
l'intègre au tour en cours ou le met en file d'attente. Il affiche `turn N` ;
enchaînez avec `mj wait --session <id> --turn N` lorsque vous voulez le
résultat. `--command-id <id>` permet de réessayer sans risque de la même façon.
À l'intérieur d'une session (`MJ_SESSION_ID` défini), `mj message` envoie un
message à une autre session de premier niveau, ou à l'un des sous-agents de
l'appelant. Les messages provenant de sessions affichent le titre et l'ID
complet de l'expéditeur, avec une instruction de réponse, et `--command-id`
identifie le message d'une tentative à l'autre.

La première ligne d'une attente indique comment le tour s'est terminé, avec les
mêmes mots que `mj sessions --session <id>`, par exemple
`turn finished (completed, end of turn) in 5.3s · 4 tool calls` ou
`turn error (failed: harness inactive) in 30.3s`. Le nombre d'appels d'outil
apparaît lorsque le tour en a fait. La ligne ne porte aucun numéro de tour : le
numéro qu'affichent `mj prompt` et `mj message` est le repère qu'accepte
`mj wait --turn`, pas un compteur. Avec `--json`, le champ `stop_reason`
conserve l'orthographe propre au harness, comme `EndTurn`, et `turn_id` et
`tool_calls` sont des champs distincts.

`mj wait` répond à l'une de deux questions :

- `mj wait --session <id> --turn <turn-id>` attend que ce tour soit terminé et
  indique comment. L'ID du tour est le numéro qu'affichent `mj new` et
  `mj message`. Une nouvelle tentative du tour par le serveur en fait partie,
  mais rien de ce qui démarre un nouveau travail : ni un tour que l'agent
  démarre de lui-même, ni un travail en arrière-plan qu'il a laissé en cours.
  Lorsque la session est encore occupée au moment où l'attente répond, la
  première ligne se termine par ce qu'elle est en train de faire, avec les mots
  du tableau de bord, par exemple
  `turn finished (completed, end of turn) in 5.3s; the session is not idle: [BG 2m10s]`.
  `--json` le transporte sous la forme `next`.
- `mj wait --session <id>` sans `--turn` attend que la session se stabilise :
  l'agent est inactif, rien n'est en file d'attente et la session peut
  recevoir un prompt. Cela inclut les tours que l'agent démarre de lui-même :
  l'attente peut donc se prolonger longtemps après la fin du tour de votre
  prompt. Pour savoir quand le tour de votre prompt s'est terminé, passez
  `--turn` ou utilisez `mj prompt`.

`mj resume` poursuit une session que `mj suspend` a suspendue. La session
conserve son id, sa transcription et son travail ; Mjolnir provisionne une
nouvelle cible et restaure le point de contrôle vérifié. Chaque sélecteur est
facultatif : l'enregistrement propre de la session fournit le profil, la cible
et l'espace de travail, et `mj resume --session <id>` est donc la commande
complète pour reprendre là où vous vous étiez arrêté. `--profile` et
`--target` reprennent ailleurs, et `--queue` détermine si les prompts mis en
file d'attente au moment de la suspension sont démarrés ou abandonnés (`start`
par défaut).

`mj resume --history <history-id>` poursuit une session trouvée dans l'index
de l'historique, quel que soit celui qui l'a exécutée : un agent qui a
recherché un travail antérieur n'a donc pas à déterminer quel type de ligne il
a trouvé. Mjolnir suit l'une de trois voies et indique laquelle il a prise. Une
session Mjolnir dont il possède encore l'enregistrement est reprise exactement
comme le fait `--session`. Une session Mjolnir dont la tâche d'archivage a
détruit l'enregistrement est restaurée : une nouvelle session démarre avec une
note de passation condensée tirée de la transcription indexée, en utilisant
`--profile` et `--target` s'ils sont fournis, et sinon le profil et la cible
enregistrés dans l'index. La session d'un autre outil (Claude Code, Codex, Kimi
Code, Grok Build, Muse) est importée depuis le répertoire personnel de ce
harness puis reprise, ce qui nécessite que la session s'y trouve encore ;
l'erreur nomme le chemin indexé afin que vous puissiez l'importer à la main si
ce n'est pas le cas. `--history` et `--session` s'excluent mutuellement, et
`--json` répond avec `action` (`resume`, `restore` ou `import`), `session_id`
et `wiki_id`.

`mj sessions --session <id>` accepte aussi un ID d'historique. Un id qui ne
désigne aucune session Mjolnir est recherché dans l'index et signalé comme
`mine`, `archived` ou `native`, avec l'outil, le chemin indexé et l'id de
session Mjolnir s'il y en a un : un agent peut ainsi expliquer ce qu'il a
trouvé avant de le poursuivre.

La commande répond dès que le démon a pris en charge la session, car la
restauration d'une archive prend plusieurs minutes. Enchaînez avec
`mj wait --session <id>`, qui bloque pendant la reprise et indique la raison en
cas d'échec, puis avec `mj set-config`, `mj prompt` et `mj message` comme pour
toute session active. Une session déjà en cours d'exécution est refusée :
suspendez-la d'abord. `mj move` est la commande pour une session active qui
doit continuer ailleurs.

`mj sessions --json` et `mj sessions --session <id> --json` incluent
`background_tasks`, avec pour chaque tâche son `id` opaque, sa `command`, son
`started_at_ms` et son `can_stop`. Utilisez
`mj stop-task --session <id> <task-id>` pour arrêter une tâche, ou `--all` pour
demander l'arrêt de toutes les tâches arrêtables actuellement listées. Les
tâches non prises en charge sont ignorées et signalées. Avec `--json`, le
résultat contient `session_id`, `accepted_task_ids`, `skipped_task_ids` et un
objet `failures` qui associe des ID de tâche à des erreurs. Tous les arrêts
choisis sont tentés ; tout échec fait sortir la commande avec un statut non
nul. L'acceptation n'établit pas que la tâche s'est terminée : examinez de
nouveau la session pour confirmer qu'elle a disparu.

`mj suspend` enregistre une copie de récupération vérifiée et libère
l'environnement. La copie ne conserve que l'état Git : branches, étiquettes,
stashes, commits, modifications indexées et non indexées des fichiers suivis,
et arbres de travail liés. Les fichiers non suivis sont perdus, sauf s'ils ont
d'abord fait l'objet d'un `git add`. Les fichiers ignorés par Git ne sont
jamais conservés. `$MJ_KEEP_DIR` n'est pas enregistré. Une copie de travail
sans isolation reste sur le disque lorsque son worker est supprimé. Passez
`--dry-run` pour examiner les fichiers non suivis, les opérations Git en cours
et la taille estimée du snapshot sans suspendre ; passez
`--discard-untracked` ou `--abort-operation` pour consentir explicitement à ces
pertes sur une copie de travail gérée ; passez `--without-checkpoint` (en
ajoutant `--yes` lorsqu'aucun point de contrôle antérieur n'existe) pour
arrêter une session et libérer son environnement sans prendre de nouveau point
de contrôle. `mj suspend` signale l'acceptation ; enchaînez avec
`mj wait --session <id>` pour observer la fin de l'opération ou un échec
signalé. Les sous-agents Mjolnir actifs d'une session sont arrêtés sans copie
de récupération propre, et seule la session est suspendue. Lorsque certains
d'entre eux n'ont pas rendu leur compte rendu, `mj suspend` affiche un
avertissement sur la sortie d'erreur standard, comme
`warning: 2 sub-agents have not handed back; suspending stops them`. Avec
`--json`, la réponse transporte `stopped_subagents`,
`subagents_not_handed_back` et `warning` (omis lorsqu'il n'y en a pas).
Lorsque la session reprend, son agent est informé des sous-agents qui ont été
arrêtés. `mj interrupt-turn` interrompt seulement le tour en cours et garde la
session disponible pour un autre prompt. `mj restart --session <id>` redémarre
sur place le harness d'agent de la session, sans déplacer ni reconstruire sa
copie de travail.

`mj purge-untracked` réécrit les anciens points de contrôle (antérieurs au
format origin-delta) des sessions arrêtées pour remplacer les contenus de
fichiers non suivis stockés par des archives vides, tout en gardant intacts
l'historique Git suivi et l'état de la transcription. Choisissez une session
avec `--session <id>` ou toutes les sessions arrêtées avec `--all` ; passez
`--dry-run` pour estimer les octets récupérés sur le disque sans modifier les
archives. Les sessions en cours d'exécution, celles qui utilisent déjà le
format origin-delta et celles dont l'archive est référencée par un état de
récupération durable sont ignorées et signalées.

`mj review start` relit le tour qu'une session vient de terminer avec le
relecteur de la session, comme le fait `/review` dans Prompt. Il répond une
fois la relecture ouverte, ce qui peut prendre quelques minutes pendant qu'un
relecteur est choisi et démarré, et échoue en indiquant la raison lorsque la
session travaille encore, a des prompts en file d'attente, est un sous-agent
ou n'a aucun relecteur utilisable. `mj review status` affiche l'état de la
relecture ouverte, le rôle du relecteur et le verdict, ou `no review is open`.
`mj review show` affiche la sortie par relecteur d'une relecture terminée, y
compris le profil, le modèle, l'effort, le compte rendu complet, le verdict et
l'utilisation de chaque relecteur. Il continue de fonctionner après la
destruction des sessions des relecteurs, qui a lieu lorsque leur rôle prend
fin. Sans `--review`, il affiche la relecture terminée la plus récente ; passez
l'id de relecture que nomme un message de verdict pour en lire une plus
ancienne. Le prompt de la conversation reste disponible pendant la relecture.
Consultez [Relecture de code](/fr/turn-review/).

`mj destroy` supprime définitivement l'enregistrement de la session active,
l'environnement et l'archive de récupération. Sa conversation est d'abord
indexée dans l'index de l'historique : `mj sessions --session <id>` peut
trouver la conversation archivée, et `mj resume --history <id>` démarre une
nouvelle session à partir de celle-ci. Cela restaure le contexte de la
conversation, pas la copie de travail supprimée ni les fichiers non exportés.
Les nouveaux clones gérés n'ont aucune branche dans le dépôt source. `mj close`
a été supprimé : utilisez `mj suspend` pour conserver la session, ou
`mj destroy` pour la supprimer (cela remplace `mj close --force`).
`mj cancel-turn` a été supprimé lui aussi ; utilisez `mj interrupt-turn`. Les
deux anciens noms échouent avec un avis qui nomme leur remplacement et
n'effectuent aucune action de cycle de vie.

`mj export` écrit un patch ou un bundle dans `--out`, ou sur la sortie
standard lorsqu'aucun fichier n'est nommé. Les exports de patch comprennent
toutes les modifications suivies. Utilisez `mj fetch` pour lire les fichiers
non suivis. `--kind branch` fait plutôt un push du travail de la session et
indique la branche et le dépôt distant. Avec `--json` et `--out`, `mj export`
affiche un objet avec le `path`, les `bytes` écrits et le `format` (`patch` ou
`bundle`) ; avec `--json` et sans `--out`, l'export lui-même reste la sortie.

`mj fetch` lit un chemin sur la cible d'une session, qui peut être un autre
hôte ou un conteneur : une session peut ainsi lire les éléments qu'une autre
session cite. Un `--path` relatif est résolu dans le répertoire où s'exécute
l'agent de la session ; un chemin absolu est lu tel que la cible l'écrit. Une
fois les liens symboliques résolus, le chemin doit se trouver dans l'espace de
travail de la session, dans ses répertoires de rapports de sous-agents ou dans
le répertoire temporaire de la cible. Un fichier est copié tel quel. Un
répertoire arrive sous forme d'archive zip ; les liens symboliques qu'il
contient sont stockés en tant que liens, sans être suivis. Fetch n'impose
aucune limite de taille. La
copie est déposée dans `$TMPDIR/mjolnir/<session>/` suivi du chemin sur la
cible, avec `.zip` après le nom d'un répertoire, et `mj fetch` affiche ce
chemin local. Par exemple, `mj fetch --session d8443f17… --path /tmp/rust-veto-cf`
affiche `/tmp/mjolnir/d8443f17…/tmp/rust-veto-cf.zip`. Avec `--json`, il
affiche le `path` local, le `kind` (`file` ou `directory`), le chemin `source`
sur la cible et les `bytes` écrits. `--stdout` écrit plutôt le fichier, ou
l'archive zip, sur la sortie standard. Les contenus de fichiers et d'archives
passent par des fichiers temporaires et des blocs d'E/S plutôt que par des
tampons mémoire contenant l'intégralité des données. Si le démon redémarre
pendant un téléchargement, la CLI se reconnecte et le réessaie
automatiquement ; un téléchargement partiel n'est jamais publié ni écrit sur
stdout.

`mj fetch --ls` liste le chemin sur la sortie standard au lieu de le copier :
les entrées d'un répertoire dans l'ordre des noms, ou le fichier lui-même.
Chaque ligne donne la taille en octets (`-` pour un répertoire), l'heure de
modification en UTC et le nom, avec `/` après un répertoire et `-> target`
après un lien symbolique. Les liens symboliques sont listés, pas suivis. Avec
`--json`, il affiche le `path` résolu et un tableau `entries` ; chaque entrée a
`name`, `kind` (`file`, `directory`, `symlink` ou `other`), `size`, `modified`
(RFC 3339, ou null lorsque la cible n'en enregistre aucune), et `target` pour
un lien symbolique. `mj transcript`
pagine par `--after-seq` ; utilisez le `next_after_seq` de la réponse pour la
page suivante. Les rôles choisis sont filtrés avant la limite de page. Le
curseur avance au-delà des entrées hors de cette sélection : une page sans
élément correspondant peut donc tout de même progresser. `latest_seq` est la
séquence la plus récente de la transcription complète. `--limit` définit un
nombre cible d'éléments correspondants par page ; les entrées liées qui ont la
même séquence restent groupées, de sorte qu'une page peut dépasser la cible.

Avec `--finished-only`, `next_after_seq` est un curseur de reprise exclusif
pour le préfixe terminé des messages d'agent : il ne dépasse jamais la séquence
du plus ancien message d'agent actuellement ouvert. Si la page atteint ce
message ouvert, le curseur s'arrête à la séquence précédente ; interrogez de
nouveau avec exactement ce curseur, et le message est renvoyé une fois que son
corps indique `streaming: false`. Si la limite de page est atteinte en premier,
le curseur est la dernière séquence renvoyée. Lorsqu'il ne reste aucun message
d'agent ouvert, il peut avancer au-delà des lignes qui ne sont pas des messages
d'agent jusqu'à `latest_seq`, même lorsque la page n'a aucun élément. Ici,
« terminé » signifie que le flux stocké était fermé au moment de la lecture.
ACP peut encore ajouter des fragments tardifs au même `stable_id` ; un
consommateur qui ne déduplique que par `stable_id` peut ignorer cette révision
ultérieure.

Chaque commande de cette section, sauf `mj events` et `mj respond`, accepte
`--json` pour afficher son résultat JSON. Pour `mj transcript`, le serveur
applique la sélection de rôles par défaut ou la sélection `--role` répétée
avant la pagination, et renvoie `next_after_seq` et `latest_seq` avec la
réponse. `--finished-only` filtre les messages d'agent et utilise le curseur
de préfixe terminé décrit ci-dessus.
`mj events` affiche toujours des lignes JSON.
`mj login`, `mj go` et les
commandes `mj daemon` n'acceptent pas `--json`. Les commandes de cette section
sont des clients de l'[API HTTP](/fr/api-reference/), qui documente les routes,
les résultats d'attente, les préconditions d'export et le bearer token que
lisent ces commandes. `mj api-info` affiche l'URL de base ; `mj api-token`
affiche le bearer token.

`mj new --workspace-id` sélectionne un espace de travail existant par son ID ; `--workspace` le sélectionne par son nom. `--project-directory` choisit le chemin du projet, `--title`, `--model` et `--effort` définissent les choix initiaux de la session, et `--prompt-file` lit le prompt initial depuis un fichier. `--json` affiche le résultat en JSON. `--no-github-credentials` refuse les identifiants à la session et à ses enfants. `--orchestrators` active les orchestrateurs pour les sous-agents Mjolnir des sessions nouvelles ou déplacées.

`mj event` met en file d'attente un événement externe de boîte aux lettres, avec une clé d'idempotence facultative ; `--wake` démarre un tour si la session est inactive. `clear-queue` annule les prompts en file d'attente, et `notices` lit les avis de nettoyage conservés, y compris après une destruction. `suspend --history-only` enregistre l'historique pour une nouvelle copie de travail ; `--fix-blockers` résout les blocages Git éligibles. `--without-checkpoint` ignore la prise d'un nouveau point de contrôle, `--yes` confirmant lorsqu'aucun point de contrôle vérifié n'existe. `--dry-run` examine les pertes sans rien modifier, et `--json` émet le résultat.

Consultez [notifications](/fr/notifications/), [utilisation et quota](/fr/usage-and-quota/) et [GitHub Watch](/fr/github-watch/).

## Variables d'environnement de l'opérateur

La plupart des comportements relèvent de la [configuration](/fr/configuration/). Ces variables d'environnement choisissent des emplacements du système de fichiers ou des binaires compagnons avant le chargement de la configuration :

| Variable | Rôle |
| --- | --- |
| `MJ_CONFIG_DIR` | Répertoire contenant `config.toml` ; remplace le répertoire de configuration de la plateforme. |
| `MJ_DATA_DIR` | Racine de la base de données, des journaux, des archives et des autres états locaux de Mjolnir. |
| `MJ_WORKER_BINARY` | Binaire de worker explicite, compatible avec la cible. |
| `MJ_WORKER_DIR` | Répertoire dans lequel sont recherchés les binaires de worker fournis. |
| `MJ_WORKER_URL` | URL de repli d'un worker distant ; elle peut contenir `{target}` et nécessite `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Empreinte hexadécimale de 64 caractères, obligatoire lorsque `MJ_WORKER_URL` est défini. |
| `MJ_VOICE_WORKER` | Exécutable local explicite du worker vocal. |
| `CODEX_HOME` | Répertoire personnel de Codex utilisé par la découverte lors de la configuration et par l'import natif. |
| `CLAUDE_CONFIG_DIR` | Répertoire personnel de Claude Code utilisé par la découverte lors de la configuration et par l'import natif. |
| `KIMI_CODE_HOME` | Répertoire personnel de Kimi Code utilisé par la découverte lors de la configuration et par l'import natif. |
| `GROK_HOME` | Répertoire personnel de Grok Build utilisé par la découverte lors de la configuration et par l'import natif. |
| `DSH_ACP_DATA_DIR` | Répertoire personnel du profil DSH utilisé par la découverte lors de la configuration et par les sessions ; l'état natif de DSH se trouve dans son sous-répertoire `dsh-home/`. |
| `DEEPSEEK_API_KEY` | Clé d'API de DSH, transmise aux sessions DSH lorsque les identifiants propres à DSH n'en contiennent aucune. Elle l'emporte sur l'`environment` du profil. |
| `XDG_CONFIG_HOME`, `XDG_DATA_HOME` | Racines, respectivement, de la configuration de Muse et du stockage externe de ses sessions natives. |
| `GH_TOKEN` / `GITHUB_TOKEN` | Jeton GitHub disponible pour la synchronisation dans chaque cible active, sauf un environnement d'exécution bare sur cette machine. |
| `SLOPCOP_TOKEN` / `SLOPCOP_SERVICE` | Connexion slopcop synchronisée dans chaque cible active, sauf un environnement d'exécution bare sur cette machine. Ces variables l'emportent sur la connexion enregistrée par `slopcop login`, comme pour slopcop lui-même. |
| `GIT_SSH_COMMAND` | Commande SSH pour le Git qu'exécute le démon afin de joindre un dépôt distant : le cache des clones (sur cet ordinateur ou sur la machine SSH qui le détient), les vérifications de la base des points de contrôle, les vérifications des arbres de travail gérés et de publication sur cet ordinateur, et la lecture de sa source par un déplacement. Si elle n'est pas définie, ces opérations utilisent une commande non interactive qui fait confiance à une nouvelle clé d'hôte à la première utilisation. Le Git qui s'exécute sur une cible suit les paramètres SSH propres à cette cible. |
| `RUST_LOG` | Filtre de journalisation du contrôleur. |

Définir `MJ_WORKER_URL` nécessite `MJ_WORKER_SHA256` ; un worker téléchargé non vérifié n'est pas accepté. Une empreinte définie sans URL est ignorée.

Exécutez `mj <command> --help` pour l'orthographe exacte de la version installée et le résumé des options. Poursuivez avec le [dépannage](/fr/troubleshooting/) pour les journaux, le diagnostic des cibles et les échecs de commande courants.
