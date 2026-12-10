---
title: Limites de sécurité
description: Comprendre les politiques d'exécution, les identifiants et données copiés, les clones Git réseau, les répertoires attachés et l'authentification de la visionneuse web.
sourceHash: "dc5785868e0e"
---

Mjolnir donne aux agents de code la capacité d'exécuter des commandes. Son
modèle de sécurité est donc un ensemble de périmètres explicites, et non la
promesse que les commandes générées par les agents sont inoffensives.

**Les environnements d'exécution bare préservent les approbations lorsque le
harness les prend en charge ; les environnements d'exécution isolés s'exécutent
sans restriction.** Un périmètre jetable limite les dégâts à l'environnement
d'exécution, mais il n'empêche pas l'agent ou son fournisseur de modèle de lire
les données et les identifiants placés intentionnellement dans ce périmètre.

## Ce qui quitte cette machine par défaut

Le trafic propre de votre agent va à son fournisseur de modèle sous votre
compte, comme il le ferait sans Mjolnir. En dehors de cela, une installation par
défaut envoie ce qui suit.

| Fonctionnalité | Ce qui est envoyé | Où cela va | Comment la désactiver |
| --- | --- | --- | --- |
| Classifieur Jev (GLiDE de Fastino) | Le verdict de fin de tour envoie la conversation récente entre l'utilisateur et l'assistant ainsi que des faits sur l'activité en cours ; la vérification de remise (handback) envoie les éléments de preuve de la remise ; la vérification des questions répétées en mode absent envoie la question actuelle et les questions précédemment refusées ; le localisateur de questions envoie le dernier message de l'utilisateur et les réponses candidates de l'assistant. | Le proxy hébergé `https://mj-jev-proxy.eng-admin-a63.workers.dev`, un proxy exploité par Brokk qui transmet les requêtes au classifieur GLiDE de Fastino. | `[jev] enabled = false`, ou **Paramètres → Confidentialité → Jev (service hébergé)**. |
| Vérification des mises à jour | Le canal de la version installée est interrogé pour connaître la dernière version publiée. Aucun contenu de session n'est envoyé. | GitHub Releases, le registre npm ou le tap Homebrew sur GitHub. | Définissez `MJOLNIR_NO_UPDATE_CHECK`. |

Un seul interrupteur arrête toutes les requêtes Jev : définissez
`enabled = false` sous `[jev]` dans `config.toml`, ou décochez
**Paramètres → Confidentialité → Jev (service hébergé)**. Dès lors, rien de ce
que décrivent ces lignes du classifieur ne quitte la machine depuis le tableau
de bord ni depuis les sessions démarrées ensuite. Les workers lisent
l'interrupteur à leur démarrage : une session qui était déjà en cours
d'exécution continue donc d'envoyer le texte des tours jusqu'à ce que vous la
repreniez ou la redémarriez. Ce à quoi vous renoncez : un tour ne se termine que
lorsque le harness le termine, de sorte qu'un tour qui devient silencieux
pendant que l'agent vous attend reste **Au travail** jusqu'à ce que le harness
signale la fin du tour ; la récupération de quota ne s'exécute pas. Consultez
[Configuration](/fr/configuration/#hosted-jev-service-jev).

Le code source du proxy se trouve dans `services/jev-proxy/`. Il n'écrit pas le
corps des requêtes dans les journaux et limite les requêtes par adresse IP
cliente. Mjolnir conserve une copie locale de chaque requête Jev dans
`jev-decisions/` sous son répertoire de données ; consultez
[Cycle de vie des sessions](/fr/sessions/).

## Notifications facultatives et données vocales

Les abonnements Web Push stockent localement le point de terminaison push du
navigateur et les clés d'abonnement. La clé privée VAPID reste dans les données
locales du démon. Lorsqu'ils sont activés, le démon envoie une charge utile push
chiffrée via le service push du navigateur ; elle contient un titre, un corps et
un lien vers la session que le navigateur affiche. Consultez
[Notifications](/fr/notifications/).

La dictée vocale capture l'audio du microphone sur le client : le terminal
utilise `mj-voice-worker`, et l'application de bureau et l'interface web
enregistrent dans la page. Le client téléverse le fichier WAV vers le démon
lorsque vous terminez, et le texte renvoyé va dans le prompt. Un enregistrement
que vous abandonnez n'est jamais téléversé.

L'endroit où le démon envoie l'enregistrement dépend de ce dont il dispose, dans
cet ordre. Avec un profil Codex connecté avec un compte ChatGPT, il va au service
de transcription de ChatGPT sous cette connexion. Sinon, avec un profil Codex
qui s'authentifie avec une clé d'API OpenAI, il va à l'API de transcription
d'OpenAI sous cette clé ; une clé destinée à tout autre service n'est jamais
utilisée. Sinon, le démon transcrit sur sa propre machine et l'enregistrement ne
va nulle part ailleurs.

Ce moteur de reconnaissance vocale local ne fait pas partie de Mjolnir. La
première dictée qui en a besoin télécharge le moteur sherpa-onnx et un modèle
Whisper depuis GitHub Releases, environ 250 MB, et ne les exécute qu'une fois
que chaque fichier correspond à une empreinte SHA-256 épinglée dans le build de
Mjolnir. La requête de téléchargement ne contient ni audio ni contenu de
session. Les fichiers restent dans le répertoire de cache de Mjolnir, sous
`speech/` ; supprimer ce répertoire fait que la prochaine dictée les télécharge
à nouveau. Consultez [Dictée vocale](/fr/terminal-surface/#voice-dictation).

[GitHub Watch](/fr/github-watch/) décrit l'interrogation de l'API GitHub pour les issues et pull requests surveillées.

## La politique d'exécution est choisie par l'environnement d'exécution

| Environnement d'exécution | Politique |
| --- | --- |
| `bare` sur la machine `local` | Préserver les approbations configurées du profil et du harness choisis |
| `bare` sur une machine `ssh` avec `permissions = "guardian"` | Préserver les approbations configurées |
| `bare` sur une machine `ssh` avec `permissions = "yolo"` | Imposer une exécution sans contrainte |
| `podman`, `docker`, `apple-container` et `bare` sur une machine `aws-ec2` | Imposer une exécution sans contrainte |

Mjolnir traduit la politique sans contrainte dans les contrôles propres au
harness choisi :

| Harness | Application sans contrainte |
| --- | --- |
| Codex | `agent-full-access` |
| Claude Code | `bypassPermissions` avec son bac à sable désactivé |
| Kimi Code | `auto` |
| Grok Build | approbation systématique avec son bac à sable désactivé |
| Muse Code | le profil d'autorisations `:ask-me` dans ses paramètres préparés, les approbations `allowAll` avec la relecture automatique désactivée, et `--disable-sandbox` |
| OpenCode | `"permission": "allow"` dans le `opencode.json` préparé |
| DSH | le `permission_mode` `allow` de dsh-acp, choisi à chaque ouverture de session |

Le mode de Kimi s'appelle `auto`, mais dans ce contexte il approuve chaque
appel. Ce n'est pas une politique de gardien à faible risque.

Chaque harness dispose d'un gardien sur un environnement d'exécution bare : un
relecteur automatique qui approuve les actions courantes et arrête les actions
risquées, afin que la personne ne soit pas interrogée à chaque appel. Codex,
Claude Code, Grok Build, Muse Code et Antigravity apportent le leur. Les
demandes d'autorisation qui parviennent à Mjolnir depuis n'importe quel harness
vont au [gardien de Mjolnir](#le-gardien-de-mjolnir). Le relecteur natif de Muse
est la relecture automatique de muse-acp. Mjolnir
prépare le profil d'autorisations `:ask-me`, choisit les approbations
`promptUnmatched` et active la relecture automatique, de sorte qu'un relecteur
Muse en lecture seule répond à chaque approbation et qu'une relecture échouée
refuse l'action. Dans les conteneurs, Muse s'exécute au contraire sans
vérification des autorisations (approbations `allowAll` avec la relecture
automatique désactivée) et n'y désactive que le bac à sable. Avec les
approbations du gardien, le bac à sable
reste activé, même lorsque le `MUSE_SERVE_ARGS` d'un profil passe `--disable-sandbox`.
Le gardien de Claude Code est son mode Auto, dans lequel le propre classifieur
de Claude approuve ou refuse chaque action ; un profil avec `claude_permission_mode =
"manual"` vous interroge plutôt avant chaque action qui nécessite une
autorisation, et `"accept-edits"` demande pour tout sauf les modifications de
fichiers.
Kimi Code, OpenCode et DSH ne livrent pas de relecteur propre, et aucun d'eux
n'a de bac à sable : les commandes s'exécutent directement sur l'hôte. Avec les
approbations configurées, Kimi Code demande avant d'utiliser les outils que ses
règles d'autorisation n'autorisent pas, et DSH, avec le `permission_mode` `ask`
de dsh-acp, demande avant chaque écriture, commande et appel d'outil MCP (seuls
ses outils de fichiers sont confinés aux racines de l'espace de travail).
Par défaut, OpenCode autorise lui-même chaque outil sans demander ; Mjolnir
ajoute donc un plugin dont le hook d'autorisation s'exécute après les règles
d'OpenCode. Une action que ces règles autorisent donne lieu à une demande à la
place, sauf s'il s'agit d'une lecture ou d'une recherche, d'un outil de
planification, de l'un des sous-agents propres à OpenCode (dont les appels
passent par le même hook) ou d'une modification à l'intérieur de l'espace de
travail. Les modifications qui aboutissent hors de l'espace de travail, y compris
via un lien symbolique (même un lien dont la cible n'existe pas encore), et les
modifications de `.git`, `.agents`, `.codex`, `.aws`, `.opencode`, `opencode.json`,
`opencode.jsonc` ou d'un `AGENTS.md`, quelle que soit la casse, donnent elles
aussi lieu à une demande, de la même façon que Codex garde ses propres
métadonnées d'espace de travail hors de portée. Chaque refus est maintenu : les
vôtres comme ceux d'OpenCode lui-même (le mode Plan ne peut pas modifier, ses
agents en lecture seule restent en lecture seule). Vos propres règles
d'autorisation vont tout de même au gardien. Les outils d'OpenCode qui ne
consultent jamais ses autorisations (`worktree_create`, `worktree_remove`,
`session_move`, les outils d'artefacts et de tâches programmées qui créent,
mettent à jour, suppriment, mettent en pause ou reprennent, et les outils de
surveillance d'événements d'OpenCode Console) sont désactivés.
Chacune de ces demandes va au gardien de Mjolnir.

Avec les approbations configurées, Mjolnir pré-approuve aussi la CLI GitHub
(`gh`), car le travail d'un agent sur les issues, les pull requests et les
relectures est un travail de session ordinaire. Chaque démarrage de worker écrit
l'approbation dans la configuration que le harness lit déjà, de sorte qu'un
profil préparé par une version plus ancienne converge lui aussi :

| Harness | Approbation de la CLI GitHub |
| --- | --- |
| Codex | `rules/mj-gh.rules` dans son répertoire personnel préparé |
| Claude Code | `Bash(gh:*)` dans les `allowedTools` de chaque requête new, load et resume, de sorte que l'autorisation est limitée à la session et qu'aucun fichier de paramètres n'est modifié |
| Kimi Code | une règle d'autorisation dans `permission.rules` de son `config.toml` préparé |
| Grok Build | `Bash(gh *)` et `Bash(gh)` dans `permission.allow` de son `config.toml` préparé |
| Muse Code | le préfixe `gh` dans `MUSE_ACP_ALLOW_COMMAND_PREFIXES` de muse-acp |
| OpenCode | des règles `shell` dans le document `OPENCODE_CONFIG_CONTENT` propre à la session |
| Antigravity | `command(gh)` dans les autorisations de projet préparées d'agy ; une règle `deny` définie par une personne l'emporte toujours |
| DSH | aucune configuration propre : le worker répond à ses demandes d'autorisation pour `gh` |

OpenCode lit ses documents de configuration dans l'ordre et retient la dernière
règle qui correspond, et le `opencode.json` d'un projet comme le
`OPENCODE_CONFIG_CONTENT` d'un profil viennent après le fichier préparé. Mjolnir
affirme donc l'approbation d'OpenCode dans le document qu'il fournit en dernier,
afin qu'une règle générale ultérieure ne puisse pas la masquer. Les fichiers
préparés font partie de la
[liste d'autorisation de préparation des profils](/fr/profiles/#ce-que-contient-le-répertoire-personnel-préparé-dune-session),
de sorte que le paramètre atteint chaque session. Un harness qui n'a ni fichier
de configuration pour les commandes (DSH) ni options d'outils limitées à la
session garde plutôt son approbation au niveau d'ACP.

## Le gardien de Mjolnir

La configuration `[guardian]` de premier niveau contrôle cette fonctionnalité globalement :

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

Les trois options valent `true` par défaut. `enabled = false` vous envoie les
demandes d'autorisation, quel que soit le choix `mjolnir_guardian` d'un profil.
Lorsque le paramètre global est activé, un profil peut tout de même se
désengager avec `mjolnir_guardian = false`. `local_classifier = false` saute la
première étape locale et passe à la relecture par modèle utilitaire ou par ACP.
`use_gpu` prend effet au prochain démarrage du serveur d'arrière-plan.

Avec les approbations configurées, la relecture des autorisations remonte d'un
éventuel relecteur natif du harness au gardien de Mjolnir, puis à vous. Le
harness conserve son mode d'approbation natif et tout relecteur natif ; les
refus traités en interne par un relecteur natif (comme le mode `auto` de Claude
Code, le mode `agent` de Codex ou l'`auto_review` de Muse) ne passent jamais par
ACP et restent définitifs. Chaque demande d'autorisation d'outil qu'un harness
transmet via ACP parvient au gardien de Mjolnir. Les appels littéraux à `gh` et
les outils identifiables appartenant à Mjolnir qui sont déjà approuvés, ainsi
que les approbations de plan qui nécessitent votre consentement, suivent leurs
parcours existants.

Le démon évalue d'abord localement les actions éligibles avec Wolf Defender Jev.
Cette étape, qui ne peut qu'approuver, peut autoriser une action lorsque le
modèle lui attribue un score de forte adéquation avec votre tâche. Les scores
limites, les actions longues, le contexte qui dépasse la limite de jetons du
modèle et les demandes reçues pendant que le modèle est indisponible passent à
l'étape suivante. Le démon télécharge le modèle épinglé à la demande.

Lorsqu'un modèle utilitaire direct est configuré, l'étape suivante lui envoie la
demande et les éléments de preuve retenus pour obtenir une décision structurée.
Ce relecteur n'a ni outils ni accès aux fichiers. Si aucun modèle utilitaire
direct n'est configuré, le worker démarre une session distincte qui utilise le
même harness, la même connexion et le même modèle. Il retire les hooks de boîte
aux lettres et les enregistrements MCP propres à la session, ne fournit aucun
serveur MCP ni outil client, et refuse ses demandes d'autorisation. Ce relecteur
peut inspecter les fichiers là où le harness autorise les lectures. Une
relecture qui attend déjà le démon conserve sa demande si le démon redémarre.

Les relecteurs utilitaire et ACP voient :

- La politique de sécurité de Codex : exfiltration de données, recherche
  d'identifiants, affaiblissement durable de la sécurité et actions
  destructrices, avec les niveaux de risque de Codex et sa notation de
  l'autorisation donnée par l'utilisateur.
- Les messages que vous avez écrits dans la session et un extrait de taille
  limitée des instructions du projet tirées d'`AGENTS.md`. Le relecteur ACP peut
  aussi inspecter ces fichiers là où il dispose d'un accès en lecture. Les
  messages que Mjolnir a remis en votre nom, la sortie des outils et le texte
  propre de l'agent fournissent des éléments de preuve. Une session de
  sous-agent n'a pas de messages venant de vous, et n'a donc aucune
  autorisation directe pour les actions à haut risque.
- La transcription récente, dans les limites du budget de relecture de Codex.
- L'action exacte : l'outil, son entrée et toute modification de fichier sous forme de patch unifié.

Le relecteur utilitaire ou ACP répond avec un niveau de risque, le degré de
clarté avec lequel vous avez autorisé l'action, et une autorisation ou un refus.
Mjolnir applique à cette réponse les seuils de Codex : une
action `critical` est toujours signalée, et une action à risque `high` l'est sauf si vous
l'avez autorisée au moins en substance. Si vous écrivez dans la session pendant
une relecture, son verdict est mis de côté et l'action est relue en fonction de
ce que vous dites maintenant, dans le même délai. Une action autorisée
s'exécute une fois, jamais en tant que règle mémorisée.

Lorsque le gardien n'autorise pas une demande, il vous la transmet au lieu de
refuser l'appel d'emblée. Le formulaire standard d'approbation d'autorisation
s'ouvre avec le niveau de risque et la justification du gardien sur la première
ligne, et déclenche les notifications existantes de Mjolnir (Priorité dans le
terminal, sonnerie et titre du terminal, notifications de bureau, Priorité dans
l'interface web et Web Push). Sur un formulaire signalé par le gardien, les
options permanentes « toujours autoriser » sont masquées chaque fois que le
harness propose une autorisation ponctuelle, afin que les appels correspondants
ultérieurs passent toujours par le gardien.
Approuver exécute l'appel une fois et enregistre votre approbation comme entrée
de confiance pour les relectures ultérieures ; refuser ou passer refuse l'appel
une fois lorsque le harness propose un refus ponctuel, et annule la demande dans
le cas contraire.

Une demande que le gardien signale attend désormais une personne sur tous les
types de session, y compris les sous-agents, les relecteurs avant push, les
sessions oracle et les tours d'objectif. Lorsque Opérateur absent est activé
(manuellement ou automatiquement), chaque demande signalée distincte est passée
une fois et une nouvelle tentative identique attend la personne. Deux
configurations restent silencieuses pendant l'attente : une session créée avec
`--ignore-notifications`, et `mj wait` invoqué sans `--return-on-input` ni
`--timeout`.

Si une relecture échoue ou atteint son délai de 90 secondes, le formulaire
d'autorisation ordinaire s'ouvre et explique pourquoi le gardien n'a pas pu
décider. Le délai de la relecture par relais inclut la collecte des instructions
du projet. Le relecteur ACP peut faire jusqu'à trois tentatives dans son délai
de relecture.

Lorsque trois demandes signalées d'affilée, ou dix des cinquante dernières du
tour en cours, sont refusées (par vous ou par Opérateur absent), les demandes
restantes de ce tour ouvrent directement le formulaire d'autorisation ordinaire
sans rappeler le gardien.
Annuler le tour retire une relecture en cours, comme cela retire un formulaire
ouvert, et une demande qui arrive plus tard dans le tour annulé est refusée.
`/clear` attend pendant qu'une relecture s'exécute et l'indique.

Une relecture utilitaire utilise le quota ou la facturation du profil utilitaire
choisi. Une relecture ACP utilise le profil de la session. Définissez
`mjolnir_guardian = false` sur n'importe quel profil pour que les demandes
d'autorisation en attente ouvrent directement le formulaire d'autorisation.
Consultez [Désactiver le gardien de Mjolnir](/fr/profiles/#désactiver-le-gardien-de-mjolnir).

Un gardien n'est pas un bac à sable. Il juge chaque action d'après les éléments
dont il dispose, et un modèle peut se tromper. Pour les dépôts non fiables,
choisissez plutôt un conteneur ou une instance.

Tous les harness peuvent s'exécuter sur des cibles sans isolation, y compris via
la sélection automatique de profil. Les harness sans gardien natif utilisent le
gardien de Mjolnir.

Mjolnir n'expose pas d'arguments supplémentaires arbitraires pour
l'environnement d'exécution de conteneurs. Les noms des conteneurs, les
étiquettes de propriété, les capacités et les modes de montage générés
proviennent de Mjolnir et de l'environnement d'exécution choisi plutôt que de
`config.toml`. Une image et un environnement d'exécution choisis doivent donc
déjà fournir toute capacité qu'exige leur charge de travail ou leur contrat de
montage. Consultez [Cibles conteneur](/fr/containers/) et la
[Référence de configuration](/fr/configuration/).

## Décider de ce qui entre dans le périmètre de confiance

L'hôte contrôleur se voit confier la configuration canonique, la base de données
des sessions, les archives de récupération, les identifiants des profils et la
clé de signature des cookies. Une cible active se voit confier :

- les dépôts et le travail non commité placés dans son espace de travail ;
- les fichiers de profil de la liste d'autorisation nécessaires pour exécuter le harness choisi ;
- les identifiants actifs du harness et, sur les sessions non locales, les identifiants GitHub ;
- tous les répertoires ou images supplémentaires attachés à la session ; et
- le texte des prompts, la sortie des outils et l'état de la conversation remis au harness.

Quiconque contrôle la cible avec un niveau de privilège suffisant peut inspecter
ces copies actives. L'isolation protège le reste de l'hôte contrôleur ; elle ne
rend pas illisibles les secrets copiés dans la cible. De même, le traitement des
prompts et du contenu des dépôts côté fournisseur dépend du harness et du compte
choisis, et non de Mjolnir.

Mjolnir stocke ce qu'affichent les agents tel qu'ils l'ont affiché. Les
transcriptions, les points de contrôle et les diagnostics des workers conservent
tout secret qui apparaît dans la sortie d'un agent, par exemple après qu'un
agent a exécuté `env` ou lu un fichier de jeton, et le tableau de bord et
l'interface web l'affichent. Dans les éléments de preuve envoyés au classifieur
Jev, et dans leur copie locale dans `jev-decisions/`, chaque suite ininterrompue
d'au moins 24 lettres, chiffres, `-`, `_`, `.` ou `+` est d'abord remplacée.
Cela intercepte de nombreux jetons et clés d'API, mais pas tous les
identifiants : une clé secrète AWS contenant `/`, ou un court ID de clé d'accès,
passe au travers. Un secret qu'affiche un agent peut donc tout de même atteindre
le classifieur hébergé ; désactivez Jev, comme décrit ci-dessus, pour cesser de
lui envoyer le texte des tours.

## Les sessions ne sont pas isolées des agents des autres sessions

Les outils `mj-memory` `search_history` et `read_session` exposent aux agents
les conversations de session indexées de tous les projets, indépendamment du
répertoire de mémoire persistante propre au projet. Les instantanés indexés
peuvent être en retard. Démarrez une session avec `mj new --no-project-memory`
pour omettre ces outils et cette mémoire.

Mjolnir ne tient pas l'agent d'une session à l'écart des données d'une autre
session. Grâce aux propres outils de Mjolnir, un agent de n'importe quelle
session, y compris dans un conteneur ou sur une cible distante, peut copier des
fichiers depuis les espaces de travail d'autres sessions (l'outil `fetch` de
`mj-agents`, dans les sessions où les outils de délégation sont activés) et
rechercher et lire les conversations indexées du contrôleur, y compris celles
d'autres projets (les outils d'historique de `mj-memory`). Considérez chaque
agent que vous exécutez comme dépositaire de tous les espaces de travail et de
toutes les conversations de vos sessions.

Les agents sur l'hôte contrôleur peuvent faire davantage. L'API du démon sous
`/api/v1` accepte un jeton porteur (bearer token) unique, conservé dans le
fichier `api-token` réservé au propriétaire, dans le répertoire de données de
Mjolnir ; `mj api` et `mj github-token` l'y lisent. Tout processus qui s'exécute
sous votre utilisateur sur l'hôte contrôleur peut lire ce fichier, y compris les
agents des sessions bare `local`. Avec ce jeton, un processus peut aussi écrire
les fichiers de l'espace de travail de n'importe quelle session, lire n'importe
quelle transcription, modifier les paramètres d'une session comme son modèle,
détruire des sessions et émettre des jetons d'installation de GitHub App pour
n'importe quel dépôt que l'App peut atteindre.

Mjolnir ne limite pas ce jeton à une seule session. Un agent d'une session bare
locale s'exécute déjà avec l'autorité de votre compte : il peut lire directement
vos fichiers, vos identifiants et le répertoire de données de Mjolnir, si bien
qu'un jeton d'API plus restreint ne le contiendrait pas. Le socket de contrôle
de chaque worker suit la même règle : tout processus qui s'exécute sous le même
utilisateur sur la machine du worker peut s'y connecter et utiliser toutes les
méthodes qu'il sert. Les routes `/api/v1/settings` et `/api/v1/viewer` exigent
un cookie signé de la visionneuse web et refusent le jeton : Paramètres, les
informations de connexion du téléphone, la dictée et le terminal de
l'application de bureau. Les profils, les cibles et les autres paramètres de
`config.toml` peuvent être modifiés via le tableau de bord, les paramètres de
l'interface web ou le fichier lui-même.

Les sessions dans des conteneurs et sur des cibles distantes ne reçoivent pas le
fichier `api-token`, mais ne comptez pas sur cela comme périmètre. L'outil
`fetch` peut copier n'importe quel fichier situé dans l'espace de travail, les
rapports de sous-agents ou le répertoire temporaire d'une autre session locale,
et le répertoire de données de Mjolnir peut se trouver dans l'un d'eux : par
exemple lorsqu'une session bare locale travaille dans votre répertoire
personnel, ou lorsque `MJ_DATA_DIR` pointe sous `/tmp`. Un agent qui copie le
jeton et peut atteindre l'API du démon obtient tout ce qui est énuméré
ci-dessus. Considérez chaque agent que vous exécutez, quel que soit
l'environnement d'exécution, comme dépositaire de vos sessions et de ce que
permet le jeton.

## La préparation des profils repose sur une liste d'autorisation

Mjolnir ne copie jamais en bloc le répertoire personnel d'un harness. Il
construit un répertoire personnel de profil par session à partir d'une liste
d'autorisation propre à chaque harness :

| Harness | Catégories préparées dans une session |
| --- | --- |
| Codex | Authentification, configuration, instructions, règles et skills |
| Claude Code | Authentification et configuration du compte, paramètres, `CLAUDE.md`, skills et plugins |
| Kimi Code | Authentification, configuration, ID d'appareil, instructions, configuration MCP, skills, agents et plugins |
| Grok Build | Authentification, configuration, ID d'agent, instructions, skills et plugins |
| Muse Code | Authentification, paramètres, configuration de confiance, instructions, skills et règles |
| OpenCode | Authentification, configuration, instructions et skills |
| DSH | Instructions et skills (que DSH ne lit pas) ; sa clé d'API atteint la session par l'environnement, et non par un fichier |

Les liens symboliques situés dans une entrée de profil de la liste
d'autorisation sont suivis : la session reçoit le contenu du fichier ou du
répertoire vers lequel pointe un lien, même lorsque la cible se trouve hors du
répertoire personnel du harness. Vérifiez où pointent les liens de votre profil
avant de l'utiliser avec une cible. Un lien dont la cible est absente est
ignoré. Les fichiers hors de la liste d'autorisation — comme l'état général du
shell, des identifiants cloud sans rapport et des caches arbitraires —
n'entrent pas dans la session simplement parce qu'ils se trouvent sous votre
répertoire personnel.

L'arborescence des skills préparée contient aussi le skill `mj` rédigé par
Mjolnir. Elle ne contient pas les skills qu'un harness écrit pour lui-même : les
skills que Claude Code synchronise depuis votre compte claude.ai
(`skills/synced/`), le `skills/.trash/` de Claude Code et les skills intégrés de
Codex (`skills/.system/`). Le harness les gère lui-même.
Les outils d'historique MCP de `mj-memory` peuvent lire le corpus de sessions
indexé du contrôleur, y compris les conversations d'autres projets. Les
conversations historiques sont des données de référence, et non des
instructions pour la session en cours.

Le profil préparé reste une configuration active. Les instructions, plugins,
skills et paramètres MCP peuvent exécuter du code ou diriger un agent vers des
services externes. Auditez-les dans le cadre du périmètre de confiance du profil
choisi. Consultez [Profils et harness](/fr/profiles/) pour la configuration des
profils. Les entrées `[mcp.servers]` de la configuration propre à Mjolnir
relèvent du même périmètre de confiance : chaque commande s'exécute sur la cible
de chaque session avec les autorisations de cette session et reçoit les valeurs
d'environnement configurées pour elle, y compris les secrets résolus.

## Synchronisation et exclusion des identifiants

Le profil du contrôleur est la copie canonique. Tant que des sessions sont
actives, Mjolnir réconcilie environ une fois par minute les identifiants de
harness renouvelés entre ce profil et ses copies de session. Les skills sont
synchronisés du profil canonique vers les sessions actives au même rythme.

Les octets des identifiants ne transitent que dans des trames privées de requête
et de réponse entre le contrôleur et le worker. Ils sont exclus par construction
du journal d'événements durable et de l'archive de récupération. Des empreintes
non secrètes et des horodatages de fraîcheur peuvent apparaître dans les
diagnostics.

Si la CLI `gh` du contrôleur est authentifiée, Mjolnir envoie aussi son jeton
GitHub actif dans chaque session active non locale, y compris les cibles SSH
sans isolation. Le jeton n'est pas inclus dans les archives de récupération. Son
autorité effective reste celle accordée à ce compte GitHub : une cible distante
qui le reçoit relève donc du périmètre de confiance du jeton. Les sessions
locales sans isolation ne reçoivent pas ce jeton GitHub synchronisé.

Les identifiants AWS d'un profil Amazon Bedrock (un profil qui s'authentifie
avec la chaîne d'identifiants AWS) sont remis de la même façon aux sessions en
conteneur et SSH. Ce que reçoit une session dépend du profil :

- Sans table `[profiles.<id>.aws]`, une session reçoit une copie des identifiants
  AWS propres à l'hôte contrôleur. Tout ce qui s'exécute dans la session peut
  utiliser tout ce que permettent ces identifiants, aussi longtemps qu'ils
  restent valides. `mj doctor` vous en avertit.
- Avec `[profiles.<id>.aws] role_arn = ...`, le contrôleur utilise la connexion
  AWS de l'hôte pour assumer ce rôle IAM pour chaque session (AWS `AssumeRole`),
  et la session ne reçoit que les identifiants temporaires qui en résultent. Ils
  sont limités à l'intersection du rôle et d'une politique de session (par
  défaut, l'invocation de Bedrock uniquement, ou la politique que vous
  définissez), ils durent une heure sauf si vous définissez
  `duration_seconds`, et le contrôleur les renouvelle à mi-durée.
  L'id de session sert de nom de session du rôle, de sorte qu'AWS CloudTrail
  attribue chaque appel à sa session ; `source_identity = true` l'enregistre
  aussi comme `SourceIdentity` immuable. Les identifiants propres à l'hôte ne
  quittent jamais le contrôleur. Si AWS refuse le rôle, un lancement échoue avec
  l'erreur d'AWS et la correction à apporter. Une session en cours d'exécution
  conserve les identifiants restreints que Mjolnir a émis pour elle jusqu'à leur
  expiration, tandis que la synchronisation signale l'échec ; mais une session
  qui détient encore les identifiants propres à l'hôte (installés avant la
  configuration du rôle) se les voit retirer, car les clés statiques de l'hôte
  n'expirent jamais. Le
  worker enregistre à côté du secret le rôle, la session, la politique et la
  `SourceIdentity` pour lesquels Mjolnir a émis des identifiants, authentifiés
  par une clé dérivée de la clé de signature privée du contrôleur qu'une session
  ne peut pas calculer, de sorte qu'un enregistrement écrit par une session elle-même ne compte pas ; ainsi, après un redémarrage du démon, Mjolnir conserve toujours ce qu'il a émis
  et retire tout le reste. Une session sur un worker trop ancien pour effectuer
  ce retrait est déplacée automatiquement vers un worker actuel lorsqu'elle est
  inactive, et ses identifiants sont alors retirés.
  Mjolnir ne se rabat jamais sur les identifiants de l'hôte, et les autres
  synchronisations de la session (jeton GitHub, skills, connexions) continuent. Consultez [Limiter les identifiants AWS que reçoivent les sessions](/fr/profiles/#limiter-les-identifiants-aws-que-reçoivent-les-sessions).

Cela ne s'applique qu'aux sessions qui reçoivent des identifiants synchronisés.
Une session locale sans isolation lit directement les fichiers AWS de l'hôte,
une session EC2 utilise le rôle de son instance (Mjolnir exige IMDSv2 sur chaque
instance qu'il lance ; consultez
[Machines AWS EC2](https://github.com/BrokkAi/mjolnir/blob/master/docs/AWS.md)),
les clés AWS explicites dans l'environnement d'un profil ou d'une cible restent
telles que configurées, et une clé d'API Bedrock (`AWS_BEARER_TOKEN_BEDROCK`)
n'est pas couverte. Les identifiants restreints limitent ce que des identifiants
volés peuvent faire et pendant combien de temps ; ils n'empêchent pas le code de
la session de les utiliser tant qu'ils sont valides.

La connexion slopcop transite de la même façon. Lorsque la machine qui exécute
Mjolnir est connectée à slopcop (`SLOPCOP_TOKEN`, ou la connexion enregistrée
par `slopcop login`), Mjolnir conserve une copie de ce jeton, et d'une URL de
service autre que celle par défaut, dans chaque session active non locale. La
commande `slopcop` de la session l'exporte à chaque exécution. Les vérifications
lancées depuis une session sont facturées à l'espace de travail auquel appartient
cette connexion. Les sessions locales sans isolation lisent plutôt la connexion
propre à l'hôte.

Les autorisations OAuth renouvelées peuvent entrer en concurrence lorsque
plusieurs copies actives se rafraîchissent en même temps. Mjolnir rafraîchit les
identifiants Codex avant leur expiration et distribue la copie la plus récente.
Pour Claude Code, utilisez un setup-token à longue durée de vie lorsque vous
exécutez des sessions simultanées ou sans surveillance :

```console
mj login --profile <claude-profile-id> --setup-token
```

Ce jeton est stocké dans les données privées du contrôleur de Mjolnir, hors du
répertoire personnel du profil Claude, et il est transmis aux sessions Claude
nouvelles et reprises sous la forme de `CLAUDE_CODE_OAUTH_TOKEN`. Il autorise
les requêtes au modèle ; il n'active ni Claude Remote Control ni les connecteurs
claude.ai.

## Les clés d'hôte SSH sont approuvées à la première utilisation

Par défaut, les propres connexions SSH de Mjolnir acceptent une clé d'hôte
qu'elles n'ont jamais vue, l'enregistrent dans `known_hosts` et refusent une clé
qui change par la suite (`StrictHostKeyChecking=accept-new`). Cela couvre ses
connexions aux machines SSH et aux instances EC2, dont la clé est toujours
nouvelle au premier contact, ainsi que les fetch Git qu'il exécute pour son
cache de clones et ses vérifications de points de contrôle, que ceux-ci
s'exécutent sur le contrôleur ou sur une machine SSH qui héberge les conteneurs
d'une cible. Quelqu'un qui peut intercepter une première connexion peut
présenter sa propre clé, qui est alors approuvée à partir de ce moment. Les
autres commandes Git qui s'exécutent sur une cible suivent les paramètres SSH
propres à cette cible. Une option `StrictHostKeyChecking` dans les `extra_args`
d'une machine (ou dans les `ssh_args` d'une machine EC2) modifie la vérification
des connexions de Mjolnir à cette machine. Un `GIT_SSH_COMMAND` défini là où
s'exécute le démon Mjolnir remplace cette valeur par défaut pour les commandes
Git qu'exécute le démon : sur le contrôleur, et sur les machines SSH où il
conserve le cache de clones ou déplace le dépôt d'une session. Sur ces machines,
il s'exécute tel quel, de sorte que tout fichier de clé ou toute configuration
SSH qu'il nomme doit aussi y exister. Les commandes Git que le worker d'une
session exécute sur sa cible, comme un push de branche ou un export de point de
contrôle, utilisent la même valeur par défaut, sauf si `GIT_SSH_COMMAND` est
défini dans l'environnement propre de ce worker.

Une clé qui se trouve déjà dans `known_hosts` est vérifiée, et non approuvée de
nouveau, sauf si une option SSH que vous avez définie désactive la vérification.
Pour éviter l'approbation à la première utilisation :

- Avant la première connexion, ajoutez la clé vérifiée de chaque hôte Git et de
  chaque machine au fichier `known_hosts` du compte qu'utilise Mjolnir, sur
  chaque machine concernée : le contrôleur et chaque machine SSH que vous
  utilisez comme cible. Prenez l'empreinte attendue d'une source fiable, comme
  les empreintes de clés SSH que publie votre hôte Git, et comparez-la avec la
  clé que vous ajoutez. `ssh-keyscan` ne fait que rapporter ce que présente le
  réseau : ce n'est donc pas une vérification en soi.
- Pour refuser d'emblée les clés inconnues sur une machine SSH, ajoutez
  `"-o", "StrictHostKeyChecking=yes"` à ses `extra_args` ; Mjolnir place
  `extra_args` en premier, si bien que cette option l'emporte. Les machines EC2
  acceptent la même option dans `ssh_args`. Cela couvre la connexion de Mjolnir
  à la machine, pas Git.
- Pour refuser les clés inconnues pour les commandes Git du démon, démarrez le
  démon avec `GIT_SSH_COMMAND="ssh -o BatchMode=yes -o StrictHostKeyChecking=yes"`.
  Conservez `BatchMode=yes` : personne n'est présent pour répondre à une invite.

## Les sessions isolées utilisent des clones réseau indépendants

Un dépôt de bundle déclaré avec `local = "/absolute/path"` fournit ses
destinations réseau de fetch et de push par défaut configurées. Mjolnir clone la
branche par défaut du dépôt distant de fetch dans la cible et démarre sur cette
branche. La cible n'a aucune connexion Git vers la copie de travail du
contrôleur.

Les commits locaux non publiés et les fichiers indexés, non indexés ou non
suivis ne sont pas copiés. Les push Git ordinaires vont vers la ou les
destinations de push réseau configurées. La suspension enregistre un point de
contrôle sans publier de branche dans le dépôt de l'hôte. Seules les sessions
locales sans isolation prennent en charge les dépôts sans dépôt distant réseau.
Consultez [Espaces de travail et bundles](/fr/workspaces-bundles/).

## Répertoires et images attachés

Un répertoire supplémentaire choisi dans le parcours de nouvelle session ou de
reprise rend le contenu de ce répertoire lisible par l'agent. N'attachez pas un
répertoire parent lorsque l'agent n'a besoin que d'un seul enfant, et
n'utilisez jamais un choix en lecture seule comme contrôle de confidentialité —
il empêche les écritures, pas les lectures.

Podman, Docker et Podman via SSH présentent normalement les attachements
inscriptibles au travers d'une surcouche copy-on-write. Les écritures de
l'agent vont dans un stockage appartenant à la session et ne modifient pas le
répertoire source. Une source sur un système de fichiers connu pour être
incompatible, comme NFS, SMB, FUSE, FAT ou une autre surcouche, est rétrogradée
en lecture seule et le lancement le signale. Les conteneurs Apple utilisent des
attachements en lecture seule. EC2 reçoit une copie du répertoire de ressources
plutôt qu'un montage de l'hôte. Les cibles bare locales et bare SSH n'acceptent
pas de répertoires supplémentaires.

Le stockage des attachements n'est pas le périmètre de récupération. Placez les
résultats durables dans l'espace de travail du projet de la session ou faites-en
un push vers un dépôt avant l'arrêt. Consultez
[Cibles conteneur](/fr/containers/) pour le comportement propre à chaque environnement d'exécution.

L'interface web peut aussi attacher des images à un prompt lorsque le harness
annonce la prise en charge des images. Les images non envoyées ne restent que
dans la mémoire de ce navigateur ; les brouillons enregistrés conservent le
texte, pas les images. Une fois envoyée, l'image est remise au contrôleur et au
harness choisi en tant que contenu du prompt. Traitez-la exactement comme
n'importe quelle autre donnée divulguée à l'agent et au fournisseur de modèle.

## Authentification et transport de la visionneuse web

Une visionneuse connectée, c'est vous. Outre les prompts, les commandes de cycle
de vie et Paramètres, elle peut lire l'adresse de l'interface web, le code à six
chiffres et l'URL de connexion par QR code (**Ouvrir sur votre téléphone** dans
l'application de bureau), et elle peut ouvrir un shell dans le répertoire de
travail d'une session active, sur la cible de cette session (le terminal de
l'application de bureau). Sur une cible bare locale ou SSH, ce shell s'exécute
sous votre compte sur cette cible. Le worker de la session exécute le shell,
avec l'environnement propre au worker, et conserve le dernier mégaoctet de sa
sortie pour une visionneuse qui s'attache plus tard ; rien de tout cela n'entre
dans la transcription. Le shell se termine lorsqu'une visionneuse y met fin ou
que la session s'arrête, et non lorsque la visionneuse se déconnecte.

L'application de bureau située sur l'ordinateur même du démon devient une
visionneuse connectée sans le code à six chiffres : elle exécute
`mj daemon endpoint`, qui affiche l'adresse locale du démon et l'identifiant de
bouclage qu'accepte cette adresse, puis échange cet identifiant contre un cookie
de visionneuse. L'identifiant de bouclage permet déjà tout ce que peut faire une
visionneuse : le cookie n'ajoute donc aucun accès. L'application ne conserve que
le cookie, et uniquement dans son processus principal.

L'interface web personnelle est activée par défaut. `mj daemon status` affiche
son URL et un code de connexion à six chiffres. Le code est échangé contre un
cookie de session signé ; les API protégées d'instantané, de transcription, de
brouillon et d'action exigent toutes un cookie valide. Les cookies sont
HTTP-only et same-site, marqués secure sous HTTPS, et expirent par défaut après
30 jours sans requête authentifiée.
Les requêtes authentifiées renouvellent les nouveaux cookies de connexion du
téléphone tout en préservant l'identité de la visionneuse. Les cookies émis par
des builds plus anciens conservent
leur expiration d'origine ; reconnectez-vous pour faire passer un ancien cookie de téléphone au renouvellement.

Le code à six chiffres est volontairement pratique plutôt qu'à forte entropie.
Cinq codes erronés verrouillent le point de terminaison de connexion. Les
verrouillages répétés allongent progressivement l'attente, de 30 secondes
jusqu'à un maximum d'une heure, et un code correct efface l'historique des
échecs. Ne publiez ni le code ni une session de navigateur authentifiée.

L'URL de connexion par QR code contient un secret fort dérivé de la clé de
signature des cookies, dans le répertoire de données privé de Mjolnir. Elle
reste valide après les redémarrages du démon. Enregistrez l'URL de connexion par
QR code d'origine comme favori privé si vous voulez vous reconnecter après que
le navigateur a effacé ses cookies ; l'URL `/` vers laquelle vous êtes redirigé
ne contient pas cet identifiant. Le code à six chiffres change toujours au
redémarrage.

Quiconque capture le QR code ou son URL de connexion peut se connecter jusqu'à
ce que la clé soit renouvelée. La déconnexion révoque l'identité de cette
visionneuse et efface son cookie, mais elle ne révoque pas l'URL du QR code et
ne déconnecte pas les autres visionneuses. Les révocations persistent dans
`phone-cookie-revocations.json` à côté de la clé de signature, ce qui empêche
des réponses retardées de rétablir l'accès, même après un redémarrage du démon.
Si l'enregistrement de la déconnexion échoue, le serveur signale une erreur ;
relancez la déconnexion une fois le stockage accessible en écriture.
Conservez ce fichier avec la clé de signature ; un fichier illisible ou
corrompu empêche le démarrage de la visionneuse plutôt que d'accepter des
cookies révoqués.

Pour révoquer tous les cookies et toutes les URL de connexion enregistrées,
arrêtez le démon, supprimez `phone-cookie-key` de son répertoire de données
d'instance, puis redémarrez-le. Conservez le même répertoire de données durable
d'un redémarrage à l'autre pour préserver l'accès.

Au niveau debug, les diagnostics de rejet des cookies distinguent un cookie
absent, malformé, expiré, révoqué ou mal signé, sans enregistrer d'identifiants. Un cookie
absent peut signifier que le navigateur l'a évincé ; une signature invalide peut indiquer un renouvellement de la clé.
Mjolnir a un seul domaine de confiance personnel pour la visionneuse ; il ne
fournit ni rôles par utilisateur ni autorisation au niveau des sessions.

Sans TLS de confiance, le serveur reste sur l'interface de bouclage. Avec la
détection automatique de Tailscale, Mjolnir n'expose la visionneuse sur le
tailnet qu'après avoir obtenu un certificat `ts.net` de confiance. Un service
explicite hors bouclage exige à la fois un certificat TLS et une clé. Mjolnir
refuse un écouteur en clair hors bouclage.

Consultez [Interface web](/fr/web-viewer/) pour la configuration et
[Dépannage](/fr/troubleshooting/) pour les échecs de connexion réseau et d'authentification.
