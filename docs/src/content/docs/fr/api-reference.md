---
title: Référence de l'API HTTP
description: Piloter des sessions Mjolnir depuis un autre programme avec les routes /api/v1 documentées, l'authentification par bearer token et les sous-commandes mj qui s'appuient sur elles.
sourceHash: "0cfb2e6b0440"
---

Le démon de Mjolnir sert une API HTTP documentée à côté de la visionneuse web.
Elle permet à un autre programme — un agent orchestrateur, un script, une tâche
de CI — d'exécuter une session en tant que sous-agent : la démarrer avec un
prompt, bloquer jusqu'à la fin du tour, lire un résultat structuré, envoyer le
prompt suivant, parcourir la transcription page par page et récupérer le
travail sous forme de diff, de fichier, de branche ayant fait l'objet d'un push
ou de bundle git.

Les sous-commandes `mj` de la [référence de la CLI](/fr/cli-reference/#piloter-une-session-depuis-un-autre-agent)
sont de minces clients de ces routes. Utilisez-les lorsque c'est possible ;
utilisez directement les routes lorsque votre appelant n'est pas un shell.

La visionneuse web partage le routeur `/api/v1` et utilise un cookie de
visionneuse signé. Les routes documentées ici constituent le contrat stable de
l'API.

## Trouver l'URL et le jeton

```console
mj api-info
```

Cette commande affiche l'URL de base et la version du contrat. `mj api-token`
affiche explicitement le bearer token destiné aux clients externes :

```text
base url   http://127.0.0.1:3765/api/v1
version    Mjolnir API 1
```

L'API est servie par l'écouteur de la visionneuse web : elle suit donc la
section `[phone]` de `config.toml`. Par défaut, il s'agit d'une adresse de
bouclage joignable uniquement depuis cette machine. Lorsque la détection de
Tailscale réussit, les mêmes routes sont aussi joignables via votre tailnet, à
l'adresse `https://…ts.net:PORT` qu'annonce la visionneuse. L'API n'est pas
servie lorsque la visionneuse est désactivée ; `mj api-info` le signale alors,
et `mj daemon status` indique l'état de la visionneuse.

## S'authentifier

Envoyez le jeton comme bearer token :

```console
curl -sS -H "Authorization: Bearer $(mj api-token)" \
  http://127.0.0.1:3765/api/v1/sessions
```

- Le fichier du jeton est créé avec le mode 0600 au premier démarrage de la
  visionneuse, et il survit aux redémarrages du démon.
- Supprimez le fichier et redémarrez le démon pour renouveler le jeton.
  L'ancien jeton cesse immédiatement de fonctionner ; rien d'autre ne change.
- Un navigateur déjà connecté à la visionneuse peut appeler ces routes avec son
  cookie de session de visionneuse à la place ; c'est ainsi qu'une page servie
  par la visionneuse peut les atteindre sans second secret.

Sans l'un ou l'autre de ces identifiants, chaque route répond `401` avec le
corps d'erreur habituel.

## En-tête de version

Chaque réponse, y compris les `401`, porte :

```text
Mj-Api-Version: 1
Cache-Control: no-store
```

Vérifiez l'en-tête avant d'analyser un corps. Une réponse sans cet en-tête ne
provient pas de cette API ; une réponse qui nomme une autre version majeure
parle un contrat que votre client ne connaît pas. `mj` refuse les deux.

## Erreurs

Un échec est un objet JSON contenant une phrase `error` :

```json
{ "error": "this session cannot take a prompt right now" }
```

Certains refus portent aussi un `code` qui nomme la raison, afin qu'un client
puisse ajouter un conseil adapté à sa propre interface. La phrase ne nomme
aucune interface. Par exemple, `subagent_choice_unavailable` signifie qu'une
nouvelle session a demandé un modèle ou un effort de sous-agent par type de
tâche global qu'aucun profil activé ne propose.

| Statut | Signification |
| --- | --- |
| `400` | La requête était mal formée : un prompt vide, un délai hors de l'intervalle 1–3 600 secondes, un chemin de fichier absolu ou contenant `..`. |
| `401` | Aucun bearer token et aucun cookie de visionneuse valide. |
| `404` | Aucune session de ce type, ou aucune transcription enregistrée pour elle. |
| `409` | La session ne peut pas faire cela maintenant : pas de capacité de prompt, pas de cible active, un tour encore en cours, aucun commit à mettre dans un bundle, aucune base enregistrée pour un diff, aucun dépôt distant de push configuré. |
| `500` | L'opération a été tentée et a échoué. Le message indique ce qui a échoué. |
| `503` | Le démon est en cours d'arrêt, ou le contrôleur n'accepte pas d'actions. |

Les messages sont écrits pour vous, le propriétaire du démon, et ils nomment de
vrais profils, de vraies cibles et de vraies erreurs git. Traitez-les comme des
diagnostics, pas comme des chaînes à comparer.

Les routes des paramètres de l'interface web et les routes `/viewer` (détails de connexion du téléphone, dictée et terminal de l'application de bureau) nécessitent un cookie de session de visionneuse authentifié ; le bearer token des agents n'y donne pas accès. Les routes du terminal et du tableau de bord sont des interfaces clientes internes privées. Certaines routes de brouillon et d'accusé de réception du routeur bearer nécessitent en outre une authentification du terminal, comme indiqué ci-dessous.

## Routes

### Obtenir un jeton d'installation de GitHub App

```text
GET /api/v1/github-token?owner=acme
GET /api/v1/github-token?repo=acme/project&repo=acme/tools
```

Le client authentifié du démon reçoit un jeton d'installation actuellement
valide pour la GitHub App configurée. Un propriétaire sélectionne son
installation et renvoie un jeton valable pour toute l'installation. Des valeurs
`repo=OWNER/NAME` répétées découvrent une installation et limitent le jeton à
ces dépôts. La réponse est `{ "token": "..." }` ; traitez-la comme un secret et
ne la journalisez ni ne la conservez jamais. La route renvoie une erreur
lorsqu'aucune App n'est configurée.
La commande [`mj github-token`](/fr/cli-reference/#jeton-de-github-app)
enveloppe cette route.

### Lister les espaces de travail

```text
GET /api/v1/workspaces
```

```json
{
  "workspaces": [
    {
      "id": "workspace-1",
      "name": "Release work",
      "created_at": "2026-09-11T07:00:00Z",
      "last_opened_at": "2026-09-17T09:12:03Z",
      "session_count": 2
    }
  ]
}
```

Les plus récemment ouverts en premier, c'est-à-dire dans l'ordre qu'utilisent
les onglets d'espaces de travail du terminal. Une instance neuve répond avec
une liste vide.

### Créer un espace de travail

```text
POST /api/v1/workspaces
{"name": "Release work"}
```

```json
{
  "workspace": {
    "id": "workspace-1",
    "name": "Release work",
    "created_at": "2026-09-17T09:12:03Z",
    "last_opened_at": "2026-09-17T09:12:03Z",
    "session_count": 0
  }
}
```

Le nom est l'identité : il est débarrassé de ses espaces de début et de fin,
doit compter de 1 à 64 caractères sans caractère de contrôle, et est unique sans
tenir compte de la casse. Nommer un espace de travail qui existe déjà renvoie
cet espace de travail au lieu d'en créer un second : un script peut donc
appeler cette route avant chaque exécution. Un nom inutilisable renvoie
**400**.

### Lister les sessions

```text
GET /api/v1/sessions
```

Par défaut, la liste comprend les sessions de premier niveau et les
sous-agents, ce qui préserve le comportement d'origine de l'API. Passez
`?all=false` pour ne lister que les sessions de premier niveau, ou `?all=true`
pour demander explicitement toutes les sessions. La CLI utilise `all=false` par
défaut ; `mj sessions --all` inclut les sous-agents.

```json
{
  "sessions": [
    {
      "id": "session-1",
      "workspace_id": "workspace-1",
      "title": "add a README line",
      "harness_kind": "claude",
      "profile_id": "profile-1",
      "target_id": "target-1",
      "bundle_id": "bundle-1",
      "state": "Running",
      "lifecycle": "live",
      "chat_phase": "idle",
      "is_idle": true,
      "has_error": false,
      "created_at": "2026-09-11T07:00:00Z",
      "updated_at": "2026-09-11T07:04:21Z"
    }
  ]
}
```

`lifecycle` vaut `live`, `starting`, `suspending`, `suspended` ou `failed`.
`chat_phase` vaut `idle`, `running`, `closing` ou `closed`.

Le détail d'une session et la session intégrée aux réponses d'attente incluent
aussi un `background_work` facultatif, tiré du snapshot actuel du worker
connecté. Son champ `known` vaut `true` lorsque l'état en arrière-plan est
synchronisé, `false` lorsqu'il ne l'est pas encore, et `null` lorsque le worker
ne signale pas cette capacité. `tasks` contient les enregistrements des tâches
connues (`id`, `started_at_ms`, `command`, `can_stop`). Le champ entier est
omis lorsqu'aucun snapshot connecté n'est disponible.

Toutes les réponses de session incluent aussi `background_tasks`, tiré de la
projection actuelle du démon. Chaque enregistrement comporte `id`, `command`,
`started_at_ms` et `can_stop`. Traitez les ID comme opaques lorsque vous
demandez un arrêt.

```text
POST /api/v1/sessions/{session_id}/background-tasks/stop
```

Envoyez `{"background_task_id":"<opaque task id>"}`. Le démon vérifie que la
tâche est toujours présente et arrêtable, puis attend l'accusé de réception du
worker et répond **202** sans corps. Une tâche qui s'est terminée ou qui ne peut
pas être arrêtée renvoie **409** ; un worker indisponible renvoie **503** ; un
échec d'arrêt du fournisseur renvoie **500**. Examinez de nouveau la session
pour confirmer la fin de la tâche.

Un prompt terminé ou une phase de discussion inactive ne prouvent pas que les
tâches en arrière-plan sont terminées. Pour Kimi, un point de contrôle de
routine nécessite `known: true` et une liste de tâches vide, en plus des
prérequis habituels d'un point de contrôle. Un export de bundle différé renvoie
**409** avec le prérequis qui l'a bloqué ; les véritables échecs de point de
contrôle renvoient **500**. Réessayez une fois l'état synchronisé et les tâches
terminées. L'absence de prise en charge par le worker nécessite un worker mis à
jour ; ne déduisez pas la sécurité d'une liste vide à elle seule.


### Obtenir une session

```text
GET /api/v1/sessions/{session_id}
```

Le même objet, plus `last_turn_outcome` lorsqu'un prompt s'est terminé sur la
session :

```json
{
  "id": "session-1",
  "last_turn_outcome": {
    "command_id": "api-7f3c",
    "accepted_ordinal": 42,
    "turn_start_position": 43,
    "completed_ordinal": 61,
    "completed_at_ms": 1788000000000,
    "outcome": { "kind": "completed", "stop_reason": "end_turn" }
  }
}
```

`outcome.kind` vaut `completed` avec une `stop_reason`, `rejected` avec un
`message`, ou `interrupted` avec un `message`. Ce champ conserve les données
brutes du harness : `completed` signifie que le harness a rendu la main, et sa
`stop_reason` peut signaler un échec. Utilisez `mj wait` ou le résultat
normalisé de l'événement `turn_ended` pour déterminer le succès. La route de
liste omet ce champ : elle est construite à partir de la projection du tableau
de bord, qui ne porte aucune identité de tour.

### Lister les options de lancement

```text
GET /api/v1/options
```

```json
{
  "revision": 1790192456730219,
  "profiles": [{ "id": "codex", "harness": "codex" }],
  "targets": [
    {
      "id": "localhost",
      "kind": "local-bare",
      "requires_project_directory": true,
      "availability": "ready",
      "host": "local"
    },
    {
      "id": "docker",
      "kind": "local-docker",
      "requires_project_directory": false,
      "availability": "ready",
      "host": "local"
    }
  ],
  "bundles": [
    {
      "id": "fixture",
      "primary_repository": "fixture",
      "repositories": [{ "id": "fixture", "destination": "fixture" }]
    }
  ],
  "hosts": [
    {
      "id": "local",
      "label": "local",
      "targets": ["docker", "localhost"],
      "stale": false,
      "refreshing": false,
      "has_error": false
    }
  ],
  "default": { "profile_id": "codex", "target_id": "localhost" }
}
```

Cette route liste les profils, les cibles et les bundles qu'une nouvelle
session peut utiliser, sans lire `config.toml`. Elle n'échoue jamais.

- `revision` identifie la configuration dont proviennent les listes. Deux
  réponses ayant la même révision décrivent la même configuration.
- `profiles[].harness` est le type de harness, comme `codex` ou `claude`.
- `targets[].requires_project_directory` vaut `true` lorsque la cible a besoin
  d'un répertoire existant (`project_directory` à la création) au lieu d'un
  bundle. Seules les cibles bare SSH exigent que ce répertoire soit un projet
  Git.
- `targets[].availability` vaut `ready` (la dernière vérification a réussi),
  `stale` (le relevé est ancien), `unavailable` (la dernière vérification a
  échoué) ou `unknown` (aucune vérification encore, ce qui est normal juste
  après le démarrage). Une cible locale Podman, Docker ou Apple container est
  aussi `unavailable` lorsque son moteur est absent ou ne répond pas, comme le
  signalent `mj doctor` et le tableau de bord. Une cible `unavailable` peut
  porter `unavailable_reason`, une phrase destinée à une personne.
- `bundles[].repositories[].github` contient une URL Git enregistrée ou une
  forme abrégée GitHub.
- `hosts` comporte une entrée par hôte ayant signalé sa capacité. Il est omis
  lorsqu'il est vide.
- `default` est le profil et la cible qu'utilise une requête de création qui
  n'en nomme aucun. Il est omis lorsqu'aucune valeur par défaut n'a été
  enregistrée.

La réponse ne contient ni identifiants, ni répertoires personnels de harness,
ni hôtes ou clés SSH, ni environnements de conteneur, ni détails AWS, ni chemins
du contrôleur.

### Créer une session

```text
POST /api/v1/sessions
```

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost",
  "bundle_id": "bundle-1",
  "project_directory": "/home/you/project",
  "branch": "main",
  "base": "origin/main",
  "title": "add a README line",
  "model": "<model-id-from-profile-config>",
  "effort": "high",
  "prompt": "add a README line"
}
```

Lorsqu'ils sont omis, `profile_id` et `target_id` suivent la valeur par défaut
enregistrée de [`GET /api/v1/options`](#lister-les-options-de-lancement) ou le
seul choix admissible. Une cible bare a besoin d'un `project_directory` sur son
propre hôte. Une cible isolée a besoin d'un `bundle_id` ou d'un
`project_directory` sur l'hôte contrôleur. Avec un répertoire seulement, un
lancement isolé trouve ou crée un bundle à partir de l'URL de fetch d'`origin`
ou du seul dépôt distant de la copie de travail.

Les sessions démarrées par cette route ne modifient ni la valeur par défaut
enregistrée, ni le choix de sous-agent mémorisé, ni ce que présélectionnera
ensuite un formulaire de nouvelle session. Seuls les lancements interactifs (le
tableau de bord, `mj go`, `mj simple` et le formulaire web ou du téléphone)
mémorisent des choix. `mj acp`, les sous-agents et les restaurations d'archive
ne le font pas.

Lorsque `model` est fourni sans `profile_id`, Mjolnir examine chaque profil
activé et utilisable, et choisit celui qui propose exactement ce modèle et,
s'il est nommé, exactement cet effort. Il les classe selon leur marge de quota,
rapportée à la réinitialisation de chaque fenêtre, en utilisant le profil par
défaut enregistré pour départager les égalités. Un profil qui se trouve
actuellement dans une fenêtre de quota de cinq heures passe après le quota
inclus sans fenêtre de ce type et après les profils dont le quota est inconnu,
mais avant les crédits payants et les profils facturés à l'usage, qui facturent
chaque requête ; un profil sans fenêtre de cinq heures en cours est classé comme
n'importe quel autre abonnement. Un abonnement dont on sait que le quota est
épuisé pour ce modèle passe en dernier. Si aucun profil configuré ne prend en
charge ce choix, la requête échoue sans modifier le modèle ni l'effort demandés.
Fournir à la fois `profile_id` et `model` fixe le profil et valide le modèle et
l'effort sur celui-ci.

Quatre champs déterminent où démarre la session :

- `at` : un ID d'objet de commit complet auquel démarrer l'espace de travail.
  Avant le premier prompt, le dépôt principal du bundle est extrait à ce
  commit. HEAD est détaché, sauf si `branch` est indiqué. Nécessite
  `bundle_id`.
- `branch` : avec `at`, le nom d'une nouvelle branche locale créée à ce commit.
  Sans `at`, la branche existante extraite dans un clone isolé ; sinon, la
  branche par défaut du dépôt distant est utilisée.
- `base` : la révision Git avec laquelle compare `mj diff`, lorsque ce n'est
  pas `at`. Sa valeur par défaut est `at`. Elle ne déplace pas la copie de
  travail. Une session de bundle la résout dans le nouveau clone : nommez donc
  un SHA de commit, une étiquette ou `origin/<branch>`. Pour l'arbre de travail
  géré d'un projet sans isolation sans `at`, l'arbre de travail démarre aussi
  ici.
- `no_later_history` : avec `at`, ne donner à l'espace de travail que `at`,
  `base` et leurs ancêtres. Consultez
  [Démarrer sans l'historique ultérieur](#démarrer-sans-lhistorique-ultérieur).

Pour démarrer une session de bundle à un commit exact sur une nouvelle branche
privée :

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "branch": "town/run-123"
}
```

`at` s'applique toujours au dépôt principal du bundle (son `primary_repo`
configuré). Les autres dépôts du bundle démarrent à la branche par défaut de
leur dépôt distant. `at` doit être un ID d'objet de commit complet, pas une
branche, une étiquette, un SHA abrégé ni une expression de révision. Mjolnir
récupère si nécessaire l'objet exact depuis origin et refuse un commit
indisponible. Une branche distante qui bouge ne peut pas modifier la révision
choisie.

Avec `at`, `branch` crée une nouvelle branche locale sans amont. La
préparation ne fait jamais de push et ne modifie jamais la copie de travail
source. Les branches existantes, les espaces de travail modifiés et les choix
invalides échouent de façon visible. `at` ne peut être combiné ni avec
`project_directory` seul ni avec `create_managed_worktree: false`.

### Démarrer sans l'historique ultérieur

Définissez `no_later_history: true` avec `at` lorsque l'agent ne doit pas voir
les commits faits après `at`, par exemple pour relire une pull request telle
qu'elle était :

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "base": "89abcdef0123456789abcdef0123456789abcdef",
  "branch": "review/pr-670",
  "no_later_history": true
}
```

L'espace de travail n'est pas un clone. Mjolnir exécute `git init`, récupère
`at` et `base` par leur ID d'objet, ce qui apporte tout leur historique et rien
de postérieur, puis extrait `at`. L'espace de travail contient alors :

- l'historique complet jusqu'à `at` et `base` : les deux commits et chaque
  commit, arbre et blob ancêtre, avec leurs véritables ID d'objet. Il n'est pas superficiel. `base` n'a pas besoin d'être un ancêtre de `at` ; il est conservé comme la référence
  `refs/mj/base`.
- la `branch` que vous avez nommée, ou une HEAD détachée.
- aucun dépôt distant `origin`, aucune branche de suivi distante, aucune
  étiquette ni aucune autre référence.

Sur les cibles conteneur avec un dépôt GitHub, le cache des clones ne monte pas
son miroir. Il monte un bundle Git qui ne contient que ce même historique, et
l'espace de travail récupère depuis celui-ci. Ailleurs, l'espace de travail
récupère depuis le réseau.

Exigences :

- `at` doit être indiqué, et `base`, s'il est indiqué, doit être un ID d'objet
  de commit complet. Il n'existe aucune branche distante ni aucune étiquette
  par rapport auxquelles résoudre un nom.
- Le bundle doit compter un seul dépôt. Les autres démarreraient avec tout leur
  historique.

La reprise et le déplacement conservent la limite. Lorsqu'ils restaurent
l'espace de travail à partir d'un point de contrôle, ils le reconstruisent à
partir du même historique, plus les commits, branches, stashes et
modifications des fichiers suivis propres à la session. Les fichiers non suivis
ne sont pas conservés, y compris la partie non suivie d'un stash
`git stash -u` : indexez ou copiez donc d'abord les nouveaux fichiers. Un
déplacement qui conserve l'espace de travail existant en conserve tout le
contenu. Avant que l'agent ne redémarre, Mjolnir supprime chaque dépôt distant
Git de l'espace de travail, y compris un dépôt distant ajouté par l'agent. Il
vérifie ensuite qu'il ne reste aucune branche de suivi distante ni aucune
étiquette, et la reprise ou le déplacement échoue s'il en trouve, y compris une
étiquette créée par l'agent. Autres limites :

- Sur une cible bare locale, la session conserve son propre espace de travail.
  Elle n'est jamais placée dans une copie de travail de l'hôte.
- La session ne peut être ni suspendue ni déplacée tant que l'espace de travail
  contient des sous-modules Git initialisés. Mjolnir refuse d'enregistrer le
  point de contrôle, car les restaurer nécessiterait l'historique ultérieur.
- Vous ne pouvez pas exporter de travail depuis le point de contrôle d'une
  session suspendue, car reconstruire l'espace de travail ailleurs nécessiterait
  l'historique ultérieur. Reprenez la session et exportez depuis celle-ci.

Ce que l'agent peut encore atteindre : ce mécanisme limite l'historique Git de
l'espace de travail. Ce n'est pas un bac à sable réseau. L'agent peut toujours
exécuter `git fetch <url>`, appeler l'API GitHub ou `gh`, ou lire le web, et
chacun de ces moyens peut montrer un travail ultérieur. Pour donner
délibérément à l'agent une révision ultérieure, demandez-lui d'exécuter
`git fetch --no-tags <url> <sha>`. Cette commande ne récupère que le commit et
ses ancêtres. Les répertoires que vous attachez avec `additional_mounts` ne
sont pas vérifiés.

`subagents` définit la politique de délégation de la session :

```json
{"subagents": {"mode": "mjolnir"}}
```

Choisissez `native` pour la délégation du harness, `mjolnir` pour des enfants
gérés par Mjolnir, ou `none` pour désactiver la délégation. Lorsqu'elle est
omise, Mjolnir est la valeur par défaut. Si elle n'est pas configurée ou est
indisponible, la session utilise `native` là où c'est pris en charge et `none`
sur Antigravity. La réponse comprend un `notice` qui décrit ce repli. Un profil Antigravity nommé refuse un choix `native` explicite. Une politique Mjolnir explicite, y compris avec `"orchestrators": true`, exige que la délégation
Mjolnir soit disponible. La délégation Mjolnir prend en charge les parents
Claude, Codex, DSH, OpenCode et Antigravity, et nécessite un choix simple,
global ou propre à la session. Un choix délicat est facultatif.

```json
{"subagents": {"mode": "mjolnir", "subtle": {"model": "gpt-6-luna", "effort": "max"}}}
```

`straightforward` et `subtle` remplacent indépendamment ces choix de tâche ; un
type omis utilise son choix global. Une session peut remplacer un type et
utiliser la configuration globale pour l'autre. Omettez `effort` pour utiliser
la valeur par défaut du harness ; `adaptive` n'est pas valide. Le modèle et
l'effort choisis doivent être disponibles pour les profils activés.
Lorsque la délégation Mjolnir est requise et indisponible, la réponse est `422`
avec le code `subagent_choice_unavailable`.
Un déplacement peut modifier explicitement la politique ; l'omettre la
conserve. Les anciennes politiques `none` et les sessions enfants restent
lisibles. Les valeurs par défaut par profil sont ignorées.

`oracle_choice` (`{"model": "...", "effort": "..."}`) permet de remplacer
facultativement le modèle de l'oracle en lecture seule de la session lors de la
création et du déplacement. Lorsque `[subagents].oracle` est configuré, toutes
les sessions qui possèdent un espace de travail reçoivent automatiquement
l'oracle. Lors d'un déplacement, l'omission conserve le remplacement du modèle
de la session.

`POST /api/v1/sessions/{session_id}/subagents` démarre un enfant avec
`task_name` et `instructions`. Le `task_type` facultatif vaut `straightforward`
ou `subtle` ; son omission utilise Straightforward pour les appelants plus
anciens. `subtle` échoue avec `409` lorsque la session n'a pas de choix
délicat. `working_directory` est facultatif. Le démon résout le remplacement
propre à la session ou le choix de tâche global et sélectionne un profil activé
selon le quota. Le lancement n'accepte plus de remplacement de `profile_id`,
`model` ou `effort`. Sans remplacement propre à la session, si les choix
globaux cessent d'être configurés, le lancement échoue avec un message qui
nomme la section de configuration manquante et l'option CLI correspondante.

`review` définit le mode de relecture de la session, en remplaçant `[review]`
pour cette session :

```json
{"review": {"mode": "push"}}
{"review": {"mode": "off"}}
```

`review.mode` accepte `off` ou `push` ; `turn` est refusé. Le champ facultatif
`reviewers` définit les choix de relecteurs. `off` désactive la relecture pour
la session. Lorsque `review` est omis, la session suit les paramètres globaux
des relecteurs. Consultez les
[paramètres par session](/fr/turn-review/#paramètres-par-session).

`no_project_memory` (booléen, `false` par défaut) démarre la session sans
mémoire de projet : rien de la mémoire de projet de l'espace de travail n'est
ajouté au contexte de l'agent, aucun répertoire de mémoire n'est proposé au
harness, et les sous-agents de la session n'en reçoivent pas non plus. Les
outils d'historique `mj-memory` ne sont pas proposés non plus. Ce choix est
enregistré avec la session et conservé lors de la reprise et du déplacement.

`no_github_events` (booléen, `false` par défaut) empêche l'observateur GitHub
d'enregistrer la session comme destinataire des événements. Les sous-agents
héritent de l'option. C'est le seul effet de cette option. Le paramètre global `[github.watch] enabled` contrôle la production des événements GitHub indépendamment de `[jev]`.

Sur une cible conteneur, la session reçoit la même limite de CPU et de mémoire
que celle que choisit le formulaire de création de la visionneuse : la taille
choisie en dernier pour cet hôte, et à défaut 4 CPU et 8 GiB. Les nouveaux
conteneurs ont besoin d'au moins 2 CPU et 4 GiB. `cpus` et `memory_bytes`
remplacent l'une ou l'autre valeur :

```json
{"remember_container_size": true, "cpus": 16, "memory_bytes": 68719476736}
```

Une taille supérieure aux totaux signalés par l'hôte reçoit la réponse `400`,
de même que l'un ou l'autre champ sur une cible qui n'est pas une cible
conteneur. Une surallocation de CPU est admise avec un avertissement. Une
surallocation de RAM est aussi admise pour Docker et Podman, y compris sous
macOS. Seules les cibles Apple `container` refusent une surallocation globale de
RAM ou un budget de RAM indisponible ou incomplet : leurs VM ne rendent pas la
mémoire libérée à macOS. La création, la reprise et le déplacement partagent
cette politique.
Un avertissement de création est renvoyé dans le champ facultatif `notice`. `remember_container_size` (booléen, `false` par défaut) enregistre la taille
choisie comme valeur par défaut pour cet hôte physique, sans modifier les
valeurs par défaut enregistrées du profil, de la cible, des lancements récents
ni des sous-agents.

Les anciennes valeurs de politique `all_models` et `single_model` sont lues
comme `mjolnir` ; les anciens sélecteurs de modèle et d'effort sont ignorés.
Cela s'applique aussi aux politiques enregistrées lors d'une reprise et d'un
déplacement sans remplacement de politique.

La création d'une session renvoie toujours son ID avant la fin de la
préparation. Attendez que la session soit prête ou examinez son échec avant
d'envoyer un prompt. Une session prête garantit que la préparation a vérifié le
commit, la branche et l'arbre de travail propre choisis.
Les accusés de réception de session indiquent la sélection de départ immuable
sous les noms `at`, `branch` et `base`, les mêmes que ceux de la requête, à
côté des ID de la session et du bundle. `base` se lit comme `at` lorsqu'aucune
autre base n'a été nommée. Une session démarrée sans l'historique ultérieur
indique aussi `no_later_history: true`. Pendant le provisionnement, ces valeurs
enregistrent une intention, pas un travail accompli.
Après l'envoi d'un prompt ou la reprise d'un point de contrôle, la copie de
travail actuelle peut différer : utilisez les métadonnées de dépôt du point de
terminaison de diff pour l'examiner. La reprise préserve le travail enregistré
au lieu de revenir à la sélection d'origine.

Réutilisez les mêmes ID de bundle et d'espace de travail pour les envois
successifs ; chaque envoi obtient sa propre copie de travail de session. Une
préparation interrompue conserve sa session et son résultat d'échec. Une
nouvelle tentative de préparation ne peut poursuivre que la même sélection dans
une copie de travail inchangée ; elle refuse d'écraser du travail. Le nettoyage
suit la suspension ou la destruction ordinaire des sessions et la politique de
sortie d'ACP. Répéter une création HTTP crée une nouvelle session plutôt que de
réessayer la précédente.

Tout le reste est facultatif. `idempotency_key` n'est
plus accepté : une requête qui le contient encore est refusée comme champ
inconnu.

```json
{ "session_id": "session-1", "turn_id": null }
```

La réponse est `201` dès que le contrôleur a publié un id.
**`turn_id` est null à la création** : provisionner une cible prend plusieurs
minutes ; le premier prompt est donc soumis en arrière-plan une fois le harness
prêt, après l'application de `model` et `effort`. Une attente sur la session
sans `turn_id` ne répond pas avant la fin de ce premier tour, puis attend que
la session se stabilise.

### Envoyer un prompt

```text
POST /api/v1/sessions/{session_id}/prompt
```

```json
{ "text": "now add a test" }
```

```json
{ "turn_id": 57 }
```

La réponse est `202` : le prompt a été accepté, pas terminé. `turn_id` est
l'ordinal d'acceptation du relais, et c'est ce qu'accepte `wait`. Une session
encore en cours de démarrage retient le prompt jusqu'à 60 secondes et
l'accepte dès que son worker s'y rattache. Un `interrupt-turn` envoyé pendant
cette rétention retire le prompt : il répond `409` et ne devient jamais un
tour. Toute autre session qui ne peut pas recevoir de prompt pour le moment
répond `409`.

Pour les opérations de récupération, fournissez un `command_id` facultatif
(également exposé sous la forme `mj prompt --command-id ID` et
`mj message --command-id ID`). Réessayer la
commande identique avec le même ID
renvoie son ordinal d'acceptation du relais d'origine. Gardez le corps
inchangé ; utilisez un nouvel ID pour une commande différente. Les clients
ordinaires peuvent l'omettre.

### Envoyer un message de session

```text
POST /api/v1/sessions/{session_id}/message
```

```json
{
  "request_id": "message-1",
  "text": "Please check the retry path.",
  "sender_session_id": "sender-session-1"
}
```

`sender_session_id` est facultatif. La CLI le définit à partir de
`MJ_SESSION_ID` lorsque cette variable est présente.

Sans `sender_session_id`, le message provient de l'utilisateur, et le démon le
soumet comme prompt de l'utilisateur, exactement comme le fait
`POST /sessions/{id}/prompt` : une session encore en cours de démarrage le
retient, une session occupée l'intègre au tour en cours ou le met en file
d'attente, et les mêmes refus s'appliquent. `request_id` est l'ID de commande
du prompt : réessayer avec le même `request_id` renvoie donc le même tour au
lieu d'envoyer un second prompt. `{session_id}` peut être un ID complet ou un
préfixe hexadécimal unique d'au moins 8 caractères. La réponse est `202` avec
le `session_id` complet, `via: "turn"` et le `turn_id` qu'accepte `wait`.

Avec `sender_session_id`, le démon exige que l'expéditeur soit une session de
premier niveau existante. Un appelant local authentifié peut se réclamer d'un
autre ID de session de premier niveau. La réponse est `202` avec `session_id`,
`via` (`mailbox`, `turn` ou `queued`) et un `turn_id` facultatif. Une session
encore en cours de démarrage accepte le message et répond avec
`via: "queued"` jusqu'à la fin du démarrage. Si le démarrage échoue,
l'expéditeur est informé que le message n'a pas été remis. La remise des
messages refuse une cible inconnue, détruite, arrêtée, l'expéditeur lui-même ou
le sous-agent d'une autre session. Un message de boîte aux lettres entre pairs
réveille un destinataire inactif ; les workers dont le protocole de relais est
inférieur à 36 reçoivent un tour en file d'attente avec la même étiquette
d'expéditeur et la même instruction de réponse.

La commande saisie `/clear` efface la conversation native dans la même session
et la même copie de travail. Son acceptation ne signifie pas qu'elle est
terminée : observez l'événement `command_ended` et le séparateur de contexte
dans la transcription avant d'envoyer la nouvelle tâche. Un effacement refusé
ou en échec n'autorise pas la réinitialisation de la copie de travail.

### Annuler les prompts en file d'attente

```text
POST /api/v1/sessions/{session_id}/queued-prompts/clear
```

```json
{ "command_id": "cancel-obsolete-input-1" }
```

L'ID est facultatif. Cette route renvoie `202` avec le `turn_id` d'acceptation
du relais, annule les saisies en file d'attente et préserve le tour actif et
l'environnement. L'équivalent en CLI est
`mj clear-queue --session ID [--command-id ID] --json`. Interrompez séparément
un tour actif si nécessaire.

### Attendre un tour

```text
POST /api/v1/sessions/{session_id}/wait
```

```json
{ "turn_id": 57, "timeout_secs": 600 }
```

Les deux champs sont facultatifs. `timeout_secs` vaut 600 par défaut et ne
peut pas dépasser 3600. Les deux formes répondent à des questions différentes.

- **Avec `turn_id`, l'attente répond lorsque ce tour s'est terminé**, et
  indique comment. Le tour est terminé dès que le worker a cessé de travailler
  sur ce prompt : l'attente se poursuit tant que le worker s'apprête à renvoyer
  la même requête (une nouvelle tentative par le serveur, qui répond pour le
  tour lorsqu'elle se termine), tant que Jev lit encore la réponse, et tant
  qu'un sous-agent enfant doit encore rendre son compte rendu. Elle n'attend rien de
  ce qui démarre un nouveau travail : un tour que l'agent démarre de lui-même,
  un travail en arrière-plan, une poursuite attendue, un prompt ultérieur ou un objectif. Pour savoir quand le tour de votre prompt s'est terminé, passez son
  `turn_id`, ou utilisez `mj prompt`.
- **Sans `turn_id`, l'attente répond lorsque la session se stabilise** : l'état
  d'activité du worker est inactif (le même état que le tableau de bord affiche
  comme inactif), rien n'est en file d'attente, la session peut recevoir un
  prompt, et un premier prompt transmis à la création s'est terminé. Cela
  inclut les tours que l'agent démarre de lui-même : cette forme peut donc
  attendre longtemps après la fin du tour de votre prompt. Elle indique ensuite
  comment le dernier tour s'est terminé ; une session sans aucun tour répond
  immédiatement `finished`.

Une session ne conserve que le résultat de son dernier tour : une attente sur
le tour 57 qui répond tardivement peut donc décrire le tour 61 ; `turn_id`
indique le tour sur lequel porte la réponse, et `requested_turn_id` répète
celui que vous avez demandé. Les prompts en file d'attente sont la raison pour
laquelle l'id explicite compte : sans lui, le résultat d'un prompt antérieur
pourrait répondre pour un prompt ultérieur.

`wait` indique comment le tour nommé s'est terminé, et rien d'autre. Une erreur
que la session a enregistrée pour une action antérieure sans rapport ne fait
pas échouer le tour sur lequel vous interrogez ; l'attente se poursuit jusqu'à
ce que ce tour se termine réellement.

Lorsque la session n'est pas inactive au moment où l'attente répond, `next`
transporte l'état d'activité du worker, le même objet que l'`activity_state`
d'une session, par exemple
`"next": { "state": "background", "started_at_ms": 1788000000000 }` après un
tour qui a laissé un build en cours. Il est absent lorsque la session est
inactive.

```json
{
  "outcome": "finished",
  "stop_reason": "end_turn",
  "final_message": "I added the line and ran the tests.",
  "turn_id": 57,
  "turn_number": 3,
  "elapsed_ms": 42318,
  "tool_calls": 6,
  "relay": { "state": "connected" },
  "session": { "id": "session-1" }
}
```

Pour `mj wait --json` et `mj prompt --json`, stdout contient la réponse JSON
même lorsque la commande se termine en échec. `finished` et `input_required`
sortent avec **0**. `timeout`, `error`, `cancelled`, `quota_limit` et `stopped`
sortent avec **1**, avec un diagnostic sur stderr. Un délai dépassé n'annule
pas le tour. Les échecs de transport ou d'authentification peuvent ne
comporter aucune réponse JSON.

Conservez stdout avant d'interpréter le statut de sortie, par exemple :

```python
result = subprocess.run(
    ["mj", "wait", "--session", session_id, "--json"],
    capture_output=True, text=True, check=False,
)
if not result.stdout.strip():
    raise RuntimeError(result.stderr)
response = json.loads(result.stdout)
# Handle response["outcome"], including timeout, before deciding whether to retry.
```

| `outcome` | Ce qui s'est passé |
| --- | --- |
| `finished` | Le tour s'est terminé normalement. |
| `error` | Le tour a échoué ou a été refusé, la session n'a pas pu être lancée ou démarrée, ou le harness a donné une raison d'arrêt que Mjolnir ne reconnaît pas. `stop_reason` et `message` précisent laquelle. |
| `cancelled` | Le tour a été annulé ou interrompu, ce que produit `interrupt-turn`. |
| `quota_limit` | Le quota d'utilisation signalé est épuisé, ou Jev a interprété la réponse comme un arrêt dû au quota. Lorsqu'une récupération de quota est enregistrée pour le tour, `message` en est l'avis, qu'une reprise soit programmée ou non : la reprise est un nouveau tour. |
| `timeout` | L'échéance est passée alors que le tour était encore en cours. Attendez de nouveau avec le même `turn_id`. |
| `stopped` | La session est suspendue ou en échec : aucun tour ne peut donc s'y terminer. `message` transporte la raison enregistrée par la session elle-même lorsqu'elle en a une, comme une reprise qui a échoué. |

- `turn_number` est la position, à partir de un, de ce tour dans la
  conversation, et `elapsed_ms` est le temps qu'il a pris entre son premier
  élément et sa dernière modification. Les deux sont absents lorsque l'attente
  s'est terminée sans tour terminé. `tool_calls` est le nombre d'appels d'outil
  effectués par le tour, absent dans le même cas.
- `final_message` est le dernier message de l'agent pendant le tour, réduit à
  du texte.
- `diagnostic`, lorsqu'il est disponible, conserve le `message` de l'échec du
  fournisseur, le `code` facultatif, `http_status` et le `reset_at` fourni par
  le fournisseur. La même explication apparaît dans `message` ; le détail de la
  session expose `last_turn_diagnostic`.
  Les détails du diagnostic persistent avec le tour et son événement de fin.
- **L'épuisement du quota d'utilisation ne programme pas de nouvelle
  tentative.** Une limite d'utilisation de Kimi reconnue renvoie `quota_limit`
  avec la raison d'arrêt `QuotaLimit`. L'appelant décide quand envoyer un autre
  prompt. Un HTTP 403 ou une erreur d'authentification ne suffit pas à lui seul
  à classer une limite de quota. Le texte de réinitialisation n'est pas une
  échéance de nouvelle tentative inventée.
- **Une nouvelle tentative par le serveur prolonge l'attente.** Lorsque le
  fournisseur refuse un tour et que Jev juge l'échec passager, le worker arme
  sa propre nouvelle tentative de ce tour et la soumet ; répondre à ce moment-là
  ferait entrer votre prompt suivant en collision avec la nouvelle tentative.
  L'attente répond lorsque la nouvelle tentative se termine, avec le résultat
  et le `turn_id` de celle-ci. Si l'échéance passe d'abord, la réponse porte
  `"capacity_retry": { "attempt": 2, "retry_at_ms": 1788000000000 }`. N'envoyez
  pas de prompt tant que ce champ est présent.
- `relay` décrit la vue en direct qu'a le démon de cette session, lorsqu'un
  acteur actif la détient :
  `{ "state": "unreachable", "detail": "ssh: connection refused" }`. `state`
  vaut `connected`, `disconnected` (rattachement en cours, ou entre deux
  tentatives), `unreachable`, `target_missing` ou `projection_integrity` ;
  `detail` est la description du problème propre à cette vue. Il figure dans
  chaque réponse d'attente et ne change jamais le résultat — c'est ce qui
  permet à un `timeout` de distinguer « le tour travaille encore » de « le démon
  ne voit pas le worker ». Une session sans acteur actif ne porte pas de champ
  `relay`, plutôt qu'un relevé inventé.

### Lire la transcription

```text
GET /api/v1/sessions/{session_id}/transcript?after_seq=0&limit=200
```

```json
{
  "session_id": "session-1",
  "latest_seq": 61,
  "execution": { "state": "idle" },
  "items": [
    {
      "stable_id": "item-12",
      "position": 43,
      "seq": 43,
      "role": "user",
      "text": "add a README line",
      "created_at_ms": 1788000000000,
      "last_changed_at_ms": 1788000000000,
      "body": { }
    }
  ]
}
```

Paginez par `seq`, pas par `position` : un message d'agent encore en cours de
diffusion conserve sa position mais prend un nouveau `seq` chaque fois que son
contenu s'allonge ; passer le plus grand `seq` que vous avez vu comme
`after_seq` suivant vous renvoie donc l'élément mis à jour au lieu de le
manquer. Une page dont le dernier `seq` est égal à `latest_seq` est à jour.
`limit` vaut 200 par défaut et est plafonné à 1000.

`role` est un mot stable — `user`, `agent`, `thought`, `tool`, `terminal`,
`plan`, `plan_proposal` ou `system` — et `text` est
l'élément réduit à du texte de la même façon que dans les autres interfaces.
`body` est l'élément brut stocké, façonné par le harness et le trafic ACP qui le
sous-tend. **`body` n'est pas stable** : lisez-le lorsque vous avez besoin d'une
structure que le texte ne peut pas transporter, et attendez-vous à ce que sa
forme change d'une version de Mjolnir à l'autre.

La transcription est lue depuis la projection durable : elle répond donc de la
même façon pendant que la session s'exécute et longtemps après sa suspension.

### Lire les messages précédents

`GET /api/v1/sessions/{session_id}/history` renvoie jusqu'à 128 éléments
stockés, dans l'ordre chronologique, sous la forme `{ "items": [{ "role": "agent", "text": "..." }],
"before": { "position": 123, "stable_id": "agent:123" }, "frontier": 456 }`.
La première requête renvoie la page la plus récente. Pour la page précédente,
passez à la fois `before_position` et `before_id` tirés de `before`. Un
`before` nul signifie le début de la conversation. Le curseur est exclusif et
utilise la position d'origine du message : les nouveaux messages et les
révisions en cours de diffusion ne décalent donc pas les pages.

Le lecteur **Messages précédents** du navigateur et le lecteur **Ctrl+PgUp** du
terminal utilisent cet historique durable. Les vues en direct conservent les
tours complets récents ; les points de contrôle contiennent toujours la
conversation complète.

### Suspendre, détruire ou interrompre un tour

```text
POST /api/v1/sessions/{session_id}/suspend
POST /api/v1/sessions/{session_id}/destroy
POST /api/v1/sessions/{session_id}/interrupt-turn
```

Ces endpoints répondent `202` lorsque la demande est acceptée. La
destruction et l'interruption du tour répondent sans contenu ; la suspension
répond avec le corps ci-dessous. L'acceptation ne signifie pas que l'opération
est terminée : examinez le cycle de vie et l'erreur de la session, ou utilisez
`mj wait` pour la suspension. Une conversation inactive, à elle seule, ne dit
rien de la fin d'une opération du cycle de vie.

La suspension enregistre une copie de récupération vérifiée avant de libérer
l'environnement. Une fois cette copie vérifiée, elle arrête les sous-agents
Mjolnir actifs de la session, sans copie de récupération qui leur soit propre,
et suspend la session seule. Une suspension qui échoue avant ce stade laisse
les sous-agents en cours d'exécution. Un sous-agent qui n'a pas rendu
son compte rendu perd le travail qu'il n'y a pas consigné. La réponse indique combien
de sous-agents la suspension arrête et avertit au sujet de ceux-là :

```json
{
  "session_id": "0123abcd…",
  "stopped_subagents": 2,
  "subagents_not_handed_back": 1,
  "warning": "1 sub-agent has not handed back; suspending stops it"
}
```

`warning` est omis lorsque chaque sous-agent arrêté avait rendu son compte rendu.
Le champ `acknowledge_active_subagents` qu'envoient les clients plus anciens
est accepté et ignoré. Pour un clone indépendant dont la publication n'est pas
vérifiée, fournissez `{"acknowledge_unpublished_work": true}` après avoir
examiné l'avertissement. Une suspension en échec signale son erreur et
préserve les ressources récupérables ; elle ne bascule jamais silencieusement
vers une destruction.

La destruction supprime définitivement l'environnement, l'archive de
récupération et l'enregistrement de la session, y compris les sous-agents,
après avoir indexé leurs conversations dans l'index de l'historique.
Une fois la destruction terminée,
`GET /sessions/{id}` renvoie `404`. La conversation indexée reste disponible
via les routes de l'API d'historique et `mj sessions --session <id>` ; la
restaurer démarre une nouvelle session à partir du contexte de la
conversation, pas à partir de l'archive de récupération supprimée.

L'interruption du tour conserve l'environnement et la session disponibles pour
d'autres prompts. Pour une session encore en cours de démarrage, elle retire
les prompts retenus pour celle-ci.
Il n'existe ni endpoint `/close` ni paramètre `force`. La
destruction n'est disponible que par son endpoint authentifié
dédié, pas par les actions génériques de la visionneuse.

### Relecture avant push

```text
POST /api/v1/sessions/{session_id}/review
GET  /api/v1/sessions/{session_id}/review
```

`POST` démarre une relecture du travail commité de la session. Il répond `202`
une fois la relecture ouverte. Les modifications suivies doivent d'abord être
commitées. Une demande qui ne peut pas démarrer répond `409` avec la raison
dans `error`.

`GET` répond `200` avec la relecture ouverte, ou `"review": null` lorsqu'aucune
n'est ouverte. Un verdict apparaît lorsqu'il est disponible. Une session
inconnue répond `404`.

### Relecture terminée

```text
GET /api/v1/sessions/{session_id}/reviews
GET /api/v1/sessions/{session_id}/reviews?review=<review_id>
```

La sortie par relecteur d'une relecture terminée, conservée après la
destruction des sessions de ses relecteurs. Sans `review`, c'est la relecture
terminée la plus récente qui répond ; avec ce paramètre, c'est la relecture
indiquée. Un id de relecture inconnu répond `404`, et une session inconnue
répond `404`.

`review` est null lorsqu'aucune relecture terminée n'est enregistrée. Sinon, il
transporte l'id de la relecture, son heure de fin et son issue (`completed`,
`failed` ou `cancelled`), et une ligne par rôle de relecture. Chaque ligne
nomme le rôle, son libellé, son id de commande, l'id de la session enfant du
relecteur, le profil, le modèle et l'effort du relecteur, le verdict du rôle,
et le tour du relecteur avec son utilisation de jetons. `handback` transporte
le texte à partir duquel le résultat du rôle a été établi : il n'est donc
présent que lorsque ce relecteur a rendu son compte rendu et que la relecture a
utilisé ce compte rendu ; un rôle en échec, en attente ou annulé n'en a pas. La
session enfant peut ne plus exister ; le tour est lu depuis la comptabilité
conservée.

### Reprendre une session suspendue

```text
POST /api/v1/sessions/{session_id}/resume
```

```json
{
  "profile_id": "codex",
  "target_id": "localhost",
  "workspace_id": "workspace-1",
  "queue": "start"
}
```

Le corps est facultatif, tout comme chacun de ses champs : l'enregistrement
propre de la session fournit le profil, la cible et l'espace de travail avec
lesquels elle s'est exécutée en dernier ; un POST sans corps signifie donc
« poursuivre cette session là où elle s'est arrêtée ». `queue` vaut `start` ou
`discard`, et détermine ce qu'il advient des prompts qui étaient en file
d'attente lors de la suspension de la session ; sa valeur par défaut est
`start`.

```json
{
  "session_id": "session-1",
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost"
}
```

La réponse est `202`, avec les paramètres qu'utilisera réellement la reprise.
Comme pour la création, elle répond avant que la session ne soit prête :
restaurer un point de contrôle sur une nouvelle cible prend plusieurs minutes.
Attendez sur la session sans `turn_id` : l'attente bloque pendant la reprise,
puis rend la main une fois la session active ; une reprise qui échoue répond
`stopped` avec la raison.

C'est la même opération que celle qu'exécute l'assistant de reprise du
terminal, avec la même vérification préalable des dépôts et la même note de
passation d'un harness à l'autre. Une session en cours d'exécution est refusée
avec `409` — suspendez-la d'abord, ou utilisez un déplacement pour changer
l'endroit où s'exécute une session active. Une session sans point de contrôle à
restaurer, comme une session dont le lancement a échoué avant son premier point
de contrôle, est elle aussi refusée avec `409` ; supprimez-la avec
`mj destroy`. Le modèle et l'effort ne font pas partie de cette requête :
appliquez-les avec `PATCH /sessions/{id}/config` une fois l'attente terminée.

### Récupérer le travail

```text
GET  /api/v1/sessions/{session_id}/diff
GET  /api/v1/sessions/{session_id}/files?path=src/main.rs
POST /api/v1/sessions/{session_id}/export
```

`diff` répond en `text/x-diff` avec un diffstat des modifications suivies par
rapport à la base de lancement de la session et une liste séparée des fichiers
non suivis. Ajoutez un ou plusieurs paramètres de requête `path` pour recevoir
un patch unifié de ces chemins suivis, y compris les modifications commitées,
indexées et non indexées. Par exemple,
`GET /api/v1/sessions/{session_id}/diff?path=src/main.rs&path=README.md`.
Les chemins sont littéraux et relatifs à la racine de la copie de travail. Les
chemins non suivis sont refusés avec `409`. Utilisez `mj fetch` pour les lire.

Ajoutez `base=<revision>` pour choisir un commit de comparaison explicite sans
modifier la base de lancement enregistrée. Les révisions Git telles que
`HEAD~2` sont acceptées. Les révisions inconnues renvoient `409`. Ajoutez
`json=true` pour recevoir du `application/json` avec `diff`, `base`, `head` et
`head_descends_from_base`. Un résumé comprend aussi `tracked_files` avec les
chemins et le nombre de lignes (ou un marqueur de fichier binaire),
`untracked_files` avec jusqu'à 500 chemins triés, et `untracked_total` avec le
nombre total. Les listes de fichiers vides peuvent être omises.

`base` et `head` sont des ID de commit résolus. `head_descends_from_base` vaut
`false` après un rebase, un amend ou un reset qui laisse la base hors de
l'historique de HEAD : la comparaison peut donc inclure des modifications de
l'historique en plus du travail de la session. Les workers plus anciens
peuvent omettre des champs ou nécessiter une mise à niveau pour ces options.

`files` lit un fichier ou un répertoire sur la cible de la session. Un fichier
répond en `application/octet-stream` avec ses octets ; un répertoire répond en
`application/zip` avec une archive de tout ce qu'il contient, dans laquelle les
liens symboliques sont stockés en tant que liens plutôt que suivis. Avec
`list=true`, la route répond plutôt en `application/json` :
`{ "path", "entries": [...] }`, où chaque entrée comporte `name`, `kind`
(`file`, `directory`, `symlink` ou `other`), `size` en octets, `modified` au
format RFC 3339 en UTC ou `null`, et `target` pour un lien symbolique. Un
répertoire liste ses entrées dans l'ordre des noms ; un fichier se liste
lui-même. Dans tous les cas, l'en-tête `x-mj-fetched-path` indique où le chemin
a été résolu sur la cible, encodé en form-urlencoded car un chemin n'est pas
forcément un texte d'en-tête valide.

Un chemin relatif est résolu dans le répertoire où s'exécute l'agent de la
session — le répertoire du dépôt principal, quel que soit le type de cible — de
sorte qu'un chemin qu'utiliserait l'agent a ici le même sens. Un `..` atteint
un dépôt voisin d'un bundle à plusieurs dépôts, comme dans
`../other/src/main.rs`, et s'arrête à la racine de l'espace de travail que
partagent ces dépôts. Une session avec un seul dépôt n'a aucun voisin à
atteindre : `..` s'y arrête donc au répertoire propre de l'agent. Un chemin
absolu est lu tel que la cible l'écrit : une session peut ainsi lire les
éléments qu'une autre session cite, comme le rapport d'un sous-agent ou une
sonde dans `/tmp`.

Une fois les liens symboliques résolus, le chemin doit se trouver dans ce
périmètre, dans le répertoire qui contient les répertoires de rapports des
sous-agents de la session, ou dans le répertoire temporaire de la cible. Un
chemin vide donne `400`. Un chemin hors de ces répertoires donne `409`, tout
comme un chemin qui n'existe pas et un worker installé avant que les
répertoires ne puissent être récupérés ; reprendre la session met le worker à
niveau. Les fichiers, les archives de répertoires et les listes n'ont aucune
limite de taille de récupération. Les réponses de fichier et d'archive sont
transmises en flux avec une longueur de contenu ; l'arrêt du démon met fin à un
flux actif. Les clients peuvent réessayer cette lecture après s'être reconnectés
au démon de remplacement. La CLI et l'outil MCP de récupération réessaient
automatiquement les transferts interrompus après le remplacement du démon.

`export` prend la forme que vous voulez :

```json
{ "kind": "patch" }
{ "kind": "branch", "branch": "review/one" }
{ "kind": "bundle" }
```

- `patch` répond avec un patch unifié de toutes les modifications suivies, en
  `text/x-diff`. Utilisez `mj fetch` pour lire les fichiers non suivis.
- `branch` fait un push du HEAD actuel de la session vers le dépôt distant de
  push du dépôt (`remote.pushDefault`, sinon `origin`) et répond
  `{ "branch": "review/one", "remote": "origin" }`.
- `bundle` répond en `application/octet-stream` avec un en-tête
  `Content-Disposition: attachment; filename="<session>-<repo>.bundle"`.
  Les octets forment un bundle git qu'accepte `git bundle verify`.

Préconditions, qui répondent toutes `409` avec la raison :

| Export | Nécessite |
| --- | --- |
| `diff`, `files`, `branch` | Une cible active. Une session suspendue n'en a pas ; utilisez le bundle. |
| `branch` | Une session inactive — un push en plein tour publierait un arbre que l'agent est encore en train de modifier —, un nom de branche valide et un dépôt distant de push configuré. |
| `diff` | Un commit de base enregistré, ou une branche de session dont le reflog indique encore son point de départ. |
| `bundle` | Des commits au-delà de la base de la session. Une session active fait d'abord l'objet d'un point de contrôle ; une session suspendue est lue depuis son dernier point de contrôle : cet export fonctionne donc aussi après la disparition de la cible. |

### Modifier ce qu'affiche le tableau de bord

```text
POST /api/v1/ui/requests
{"from_session_id": "3f2a…", "action": {"kind": "stage_settings",
  "edits": [{"path": ["notify", "bell"], "value": false}]}}
```

```json
{"id": 4, "dashboards": 1}
```

Chaque tableau de bord du terminal rattaché applique la demande comme si la
personne avait appuyé sur les touches. `action.kind` vaut l'une des valeurs
suivantes :

- `pane_size`, avec `pane` (`sessions`, `targets` ou `profiles`) et `size`
  (`minimized`, `standard` ou `maximized`).
- `show_session`, avec `session_id` et `placement` (`main`, `right` ou
  `below`).
- `stage_settings`, avec `edits`, une liste de chemins et de valeurs de
  Paramètres.

Les paramètres préparés ouvrent Paramètres avec les modifications remplies mais
non enregistrées ; seul l'Enregistrer de la personne les écrit : cette route ne
modifie donc jamais la configuration. `from_session_id` est facultatif et nomme
la session dont l'agent a fait la demande, pour l'avis du tableau de bord. Le
démon vérifie la demande entière avant de la publier : une session, un
paramètre ou une valeur inconnus renvoient **400** avec la raison, et rien
n'est affiché. Si aucun tableau de bord n'est rattaché, la route renvoie
**409**. `dashboards` compte les tableaux de bord qui étaient rattachés pour
recevoir la demande. La visionneuse web n'agit pas sur ces demandes.

## Équivalents en CLI

| Commande | Route |
| --- | --- |
| `mj api-info` | — (affiche l'URL de base) |
| `mj workspaces list` | `GET /workspaces` |
| `mj workspaces create <name>` | `POST /workspaces` |
| `mj sessions` | `GET /sessions` |
| `mj sessions --session <id>` | `GET /sessions/{id}` |
| `mj new` | `POST /sessions` |
| `mj prompt --session <id> <text>` | `POST /sessions/{id}/prompt`, puis `POST /sessions/{id}/wait` sur le tour renvoyé |
| `mj message --session <id> <text>` | `POST /sessions/{id}/message` (depuis votre propre shell, sans `sender_session_id`) |
| `mj wait --session <id>` | `POST /sessions/{id}/wait` |
| `mj transcript --session <id>` | `GET /sessions/{id}/transcript` |
| `mj diff --session <id> [<path>...]` | `GET /sessions/{id}/diff`, avec un paramètre de requête `path` par fichier choisi |
| `mj export --session <id> --kind patch\|branch\|bundle` | `POST /sessions/{id}/export` |
| `mj fetch --session <id> --path <path> [--ls]` | `GET /sessions/{id}/files?path=[&list=true]` |
| `mj suspend --session <id>` | `POST /sessions/{id}/suspend` |
| `mj resume --session <id>` | `POST /sessions/{id}/resume` |
| `mj destroy --session <id>` | `POST /sessions/{id}/destroy` |
| `mj interrupt-turn --session <id>` | `POST /sessions/{id}/interrupt-turn` |
| `mj review start --session <id>` | `POST /sessions/{id}/review` |
| `mj review status --session <id>` | `GET /sessions/{id}/review` |
| `mj review show --session <id> [--review <id>]` | `GET /sessions/{id}/reviews[?review=<id>]` |
| `mj stop-task --session <id> <task-id>` | `POST /sessions/{id}/background-tasks/stop` |
| `mj ui pane\|show\|settings …` | `POST /ui/requests` |

Ces commandes acceptent `--json`. `mj stop-task` affiche son rapport global des
ID de tâches acceptées, ignorées et en échec ; les autres commandes affichent
la réponse de la route sans la modifier.

## Une exécution complète

```console
mj workspaces create scripts
mj new --workspace scripts --profile codex --target localhost --project-directory . \
  "add a README line"
mj wait --session <id>
mj prompt --session <id> "now add a test"
mj diff --session <id>
mj export --session <id> --kind bundle --out work.bundle
mj suspend --session <id> --acknowledge-unpublished-work
```

`mj transcript --session <id>` répond toujours après la suspension : la
projection et l'enregistrement de la session sont conservés. Consultez le
[cycle de vie des sessions](/fr/sessions/) pour ce que font la suspension et la
reprise, et les [limites de sécurité](/fr/security/) pour ce à quoi le jeton
donne accès.


## Découvrir et modifier les paramètres du modèle

`GET /api/v1/profiles/{profile_id}/config` renvoie `model`, `models`, `efforts`
et `observed_at` (en secondes Unix). Chaque choix contient sa `value` exacte,
son `name` d'affichage et une `description` facultative. Ajoutez
`?model=<value>` pour découvrir les choix d'effort de ce modèle. La liste ne
contient que ce que laisse passer la liste d'autorisation `models` du profil
(son modèle actuel est toujours listé) ; ajoutez
`?unrestricted=true` pour obtenir tout ce qu'annonce le harness. Un cache vide est rempli automatiquement par une
sonde du harness sans prompt ; aucune session de projet ni aucun conteneur n'est
créé. La première consultation peut installer le harness géré sur le contrôleur
et prendre plusieurs minutes. La découverte nécessite actuellement un
contrôleur Unix disposant des prérequis d'installation du harness et d'un accès
au fournisseur du profil.

Le cache persiste après les redémarrages du démon, expire au bout de 24 heures,
et sa clé dépend des paramètres du profil et de la version d'installation du
harness. Les efforts sont mis en cache par modèle. Les consultations à froid
simultanées partagent la découverte. Les échecs de sonde restent réessayables
et renvoient `503` avec leur cause. Les workers gérés actifs dont le build
correspond actualisent leurs entrées propres à chaque modèle. Les harness en
conteneur restent la référence pour les paramètres qu'ils acceptent
réellement.

`POST /sessions` découvre et valide automatiquement le `model` et l'`effort`
demandés avant la mise en bundle ou le provisionnement. Un sélecteur inconnu
renvoie `400` avec les valeurs disponibles, après actualisation des choix en
cache. Lorsque `profile_id` est omis, le démon utilise le profil par défaut
enregistré comme point d'ancrage de l'admissibilité et classe les profils qui
proposent la sélection demandée selon leur marge de quota, rapportée aux heures
de réinitialisation des fenêtres, les profils facturés à l'usage (clé d'API)
passant après chaque profil par abonnement auquel il reste ou peut rester du
quota. Les paramètres sont appliqués en commençant par le modèle, puis l'effort
à l'aide des choix mis à jour du modèle. Un échec ultérieur de configuration
côté cible laisse la session disponible pour être réparée et est signalé par
`wait`. Il ne consomme pas de tour de prompt.

Les réponses de session incluent `config_options`, avec pour chaque paramètre
sa `key`, son `label`, sa valeur `current` et ses `choices`. Appliquez un
paramètre avec :

```http
PATCH /api/v1/sessions/{session_id}/config
Content-Type: application/json

{"key":"model","value":"kimi-code/k3"}
```

La route attend que le paramètre soit appliqué et renvoie la session mise à
jour. Les choix annoncés invalides renvoient `400` ; une commande de
configuration refusée renvoie `409` avec sa raison. L'initialisation doit être
terminée avant que les appelants ne modifient des paramètres ou n'envoient un
autre prompt. Après avoir réparé une initialisation en échec, soumettez
explicitement un nouveau prompt ; le premier prompt d'origine n'est pas rejoué.

```sh
mj models --profile kimi --json
mj models --profile kimi --model kimi-code/k3 --json
mj set-config --session "$id" --key model --value kimi-code/k3 --json
mj set-config --session "$id" --key effort --value high --json
```

## Choix de l'espace de travail et arrêt du provisionnement

`GET /api/v1/sessions?workspace_id=<id>` filtre la liste des sessions. La CLI
résout `mj sessions --workspace <name>` en cet ID d'espace de travail. Sans
sélecteur, la liste comprend tous les espaces de travail.

`POST /api/v1/sessions` accepte `workspace_id`. Lorsque la requête n'en nomme
aucun, elle utilise le seul espace de travail de l'instance lorsqu'il y en a
exactement un. Une instance sans espace de travail répond `409` et indique
comment en créer un, et une instance qui en compte plusieurs nécessite un
`workspace_id` explicite. Aucune session n'est placée dans un espace de travail
que le tableau de bord et la visionneuse ne listent pas. Le `mj new` de la CLI
nomme toujours son espace de travail. `GET /api/v1/workspaces` et
`POST /api/v1/workspaces` sont les routes permettant de choisir délibérément.

La suspension (`POST /api/v1/sessions/{session_id}/suspend`) est acceptée pendant
le provisionnement ou pendant qu'une autre opération du cycle de vie est en
cours. Elle annule le travail annulable, empêche le prompt initial, attend que
l'ancienne opération libère la propriété, puis effectue le nettoyage. Les
suspensions répétées rejoignent la même opération.
Le `wait` d'une session en cours de suspension renvoie `stopped`, y compris
lorsqu'une initialisation antérieure a échoué. Les erreurs de nettoyage restent
visibles dans l'état de la session. Une suspension dont le redémarrage du worker
échoue laisse la session en `error`, avec l'échec enregistré dans son état.
Réessayez la suspension après avoir résolu l'erreur. N'utilisez `mj destroy`
que si vous avez l'intention d'abandonner l'environnement et la copie de
récupération.

La CLI et `mj api-info` sondent la prise en charge de l'API et obtiennent les
identifiants par le contrôle authentifié. Un
démon antérieur à cette API produit une instruction `mj daemon restart`
explicite ; aucun redémarrage n'est effectué automatiquement. Les visionneuses
désactivées, les échecs de connexion, les versions d'API incompatibles et les
jetons manquants ont des diagnostics distincts.


## Utilisation et transcriptions filtrées

`GET /api/v1/sessions/{id}/usage?after_seq=0&limit=200` renvoie les `turns`
enregistrés, `next_after_seq`, `latest_seq`, `totals` et `coverage`. Reprenez
avec `next_after_seq`. Chaque tour comprend l'identité de la commande, la
séquence de fin, le résultat et un `usage` facultatif. Les réponses d'attente
incluent aussi l'utilisation de ce tour lorsqu'elle est signalée. Les
enregistrements persistent après la suspension et le redémarrage du démon.
L'historique commence avec les événements projetés par cette version ;
l'utilisation antérieure n'est pas reconstituée.

La portée de l'utilisation vaut `turn`, `last_request` ou `unspecified`.
L'adaptateur Claude géré signale le tour entier. L'adaptateur Codex géré 1.11.2
signale la consommation sur l'ensemble des requêtes au modèle d'un prompt, y
compris en cas d'annulation. Les références inconnues après une reprise, les
rapports manquants ou les réinitialisations de compteurs conservent une couverture
incomplète (`unspecified`). Les adaptateurs Codex plus anciens et les rapports
historiques conservent la portée `last_request`. Les métadonnées natives du
registre des prompts de Grok et les notifications de fin correspondantes
signalent la consommation du tour entier ; les rapports explicitement
incomplets conservent la portée `unspecified`. Les rapports de Kimi conservent
la portée `unspecified`. L'adaptateur Muse géré 0.4.3 et les versions
ultérieures signalent l'utilisation du tour entier dans la réponse au prompt et
omettent le rapport lorsque le backend n'a signalé aucun appel au modèle ; les
adaptateurs Muse plus anciens ne produisent aucun rapport de jetons.
Seuls les rapports connus portant sur le tour entier contribuent à `totals`.
Chaque compteur comprend `tokens` et `reported_turns` ; `coverage` compte les
tours enregistrés, les rapports complets, les rapports partiels de type
last-request, les rapports non spécifiés et les rapports manquants. Un compteur
absent reste absent. Ce sont des totaux signalés pour les tours couverts, pas
une estimation de facturation.
L'utilisation de Grok et de Muse peut aussi porter `provider_details` :
`model_calls`, `api_duration_ms`, `elapsed_ms` du fournisseur, `cost` et une
table `model_usage` dont les clés sont les ID de modèle exacts du fournisseur
(par exemple `grok-4.6-build`), tous facultatifs. Muse signale
`model_calls`, `api_duration_ms` et
`model_usage`, et aucun coût : l'offre Muse est décomptée par abonnement, un
tour ne porte donc aucun prix. Chaque ligne de modèle utilise les mêmes champs
de jetons normalisés. L'entrée complète inclut déjà les lectures et les
créations de cache ; la sortie inclut déjà le raisonnement. N'ajoutez pas de
nouveau ces sous-ensembles à l'entrée ou à la sortie, et n'ajoutez pas les
lignes de modèle au total de premier niveau du tour.

Le `cost` d'un tour porte des `usd_ticks` entiers exacts (10¹⁰ ticks par USD),
leur valeur décimale exacte `usd` sous forme de **chaîne**, et `is_partial`. Un
coût partiel est un sous-total signalé, pas une facture complète. Un coût
manquant signifie inconnu, pas gratuit. Le temps écoulé du fournisseur est
distinct du `elapsed_ms` de premier niveau de l'attente de Mjolnir. Les
rapports en double issus de la réponse et des notifications sont rapprochés par
l'identité native du prompt, pas additionnés.
Ces détails sont collectés pour les tours à venir ; l'utilisation historique
manquante reste manquante. Mettez à niveau le contrôleur avant les workers :
les nouveaux workers exigent des lecteurs du protocole de relais 13 pour
préserver les détails du fournisseur lors de la vérification des empreintes
des événements. Les nouveaux contrôleurs peuvent toujours lire les workers et
les enregistrements plus anciens.

`provider_session_cost`, lorsqu'il est présent, est le dernier montant cumulé
de la session signalé par le fournisseur, avec la devise et l'horodatage de
l'observation. Il n'est pas additionné d'une réinitialisation de session du
fournisseur à l'autre. L'occupation de la fenêtre de contexte ne correspond pas
à des jetons consommés.

`GET /api/v1/sessions/{id}/transcript?role=agent&role=user&after_seq=0&limit=200`
filtre les rôles choisis avant d'appliquer la limite. Envoyez `role` une fois
pour un rôle, ou répétez-le pour en choisir plusieurs. Les rôles sont `user`,
`agent`, `thought`, `tool`, `terminal`, `plan`, `plan_proposal` et `system`.
Omettez `role` pour obtenir tous les éléments ; cette valeur par défaut de
l'API est inchangée. Utilisez `next_after_seq` pour reprendre, y compris pour
les pages filtrées vides. Lorsqu'il ne reste plus d'élément correspondant, le
curseur avance au-delà des rôles exclus jusqu'à `latest_seq`. La limite
demandée est souple lorsque plusieurs éléments partagent une séquence
d'événement : tous les éléments liés voyagent ensemble, de sorte que la
pagination ne peut pas les sauter. Les mises à jour en cours de diffusion sont
toujours renvoyées lorsque leur séquence avance.

Ajoutez `finished_only=true` pour ne demander que les éléments d'agent dont
`body.streaming` vaut `false` ; cette option ne modifie pas la réponse par
défaut. Elle implique `role=agent` : omettre `role` ou ne fournir que
`role=agent` fonctionne, tandis qu'inclure tout autre rôle renvoie
`400 Bad Request`. Dans ce mode, `next_after_seq` est un curseur de reprise
exclusif pour le préfixe terminé : il ne dépasse jamais la séquence du plus
ancien élément d'agent actuellement ouvert. Lorsque la limite de page est
atteinte avant cette barrière, le curseur est la dernière séquence renvoyée ;
sinon, il avance à travers les lignes filtrées qui ne sont pas des éléments
d'agent jusqu'à juste avant la barrière, ou jusqu'à `latest_seq` lorsqu'aucun
élément d'agent n'est ouvert. Passez exactement ce curseur lors de
l'interrogation suivante ; l'élément ouvert reste admissible et est renvoyé à
la fermeture de son flux. `latest_seq` reste la séquence la plus récente sur
l'ensemble des rôles et n'est pas un curseur de reprise pour ce mode.

Fermé signifie que `body.streaming` valait `false` lors de la lecture de la
projection. ACP peut encore ajouter ensuite des fragments tardifs au même
`stable_id`, ce qui fait avancer la séquence de cet élément. Un consommateur
qui ne déduplique que par `stable_id` peut ignorer cette révision tardive ;
l'interrogation en mode terminé uniquement ne promet pas la remise des
fragments postérieurs à la fermeture.

```sh
mj usage --session SESSION --json
mj transcript --session SESSION --role agent --limit 20 --json
```


## Suivre les événements et l'activité en cours

`GET /api/v1/events` diffuse des événements envoyés par le serveur (SSE) avec
la même authentification et les mêmes en-têtes de version que les autres
routes v1. Les filtres facultatifs `session_id` et `workspace_id` s'appliquent
ensemble. Le filtrage par espace de travail utilise l'espace de travail actuel
de la session.

Sans curseur, le flux suit les nouveaux événements durables à partir de la
frontière actuelle de la base de données. Utilisez `after_seq=0` pour rejouer
tout l'historique durable conservé, ou reprenez après la dernière séquence
remise avec `after_seq=N` ou l'en-tête `Last-Event-ID: N`.
Les curseurs contradictoires, les valeurs négatives ou hors limites et les
curseurs en avance sur cette base de données renvoient 400. Les ID de séquence
sont globaux ; les trous dans un flux filtré sont normaux.

Chaque trame SSE durable a un `id` égal à sa séquence et un `event` qui
correspond au `type` JSON. Par exemple :

```text
id: 42
event: input_resolved
data: {"seq":42,"session_id":"SESSION","recorded_at_ms":1789200000000,"type":"input_resolved","data":{"elicitation_id":"REQUEST","turn_id":12,"action":"accept"}}

```

| Événement | `data` |
| --- | --- |
| `turn_started` | `turn` : ID de commande du prompt, `accepted_ordinal` (l'ID de tour de l'API, lorsqu'il est connu), position de départ dans la transcription et horodatage de début. |
| `turn_ended` | `turn` : identité de la commande et du tour, ordinal et horodatage de fin, résultat et utilisation signalée facultative. |
| `command_ended` | Identité de la commande, propriétaire, type, résultat structuré, et cause et corrélation facultatives. |
| `session_fault` | `reason` typée, `message` et `command_id` nullable pour un échec au niveau de la session. |
| `legacy_notice` | `original_type`, `message` et `command_id` nullable pour les diagnostics historiques non classés. |
| `input_required` | `turn_id` nullable ; `request` contient l'élicitation ACP normalisée et le schéma de réponse pour une saisie structurée. Il est absent lorsque Jev termine un tour avec `awaiting_input`. |
| `input_resolved` | `elicitation_id`, `turn_id` nullable et `action` ; `cleared` signifie que la demande a disparu sans qu'une réponse explicite ait été observée. |
| `activity_changed` | État actuel transitoire : `activity` contient le `state` de l'interface, `details` nullable, `is_idle`, `waiting_for_input` et `capacity_retry`. Ces trames n'ont pas d'`id` SSE. |

Les événements terminaux décrivent l'objet qui s'est terminé. Un `turn_ended`
en échec est le signal qu'un prompt accepté a échoué. Un `command_ended` en
échec décrit son opération de contrôle ou de shell ; il n'établit pas l'échec
d'un tour d'agent. `session_fault` enregistre un problème au niveau de la
session, pas une modification rétrospective des tours terminés. Ces événements
ne prescrivent ni nouvelles tentatives ni pauses automatiques.

`turn.outcome.kind` vaut `completed`, `input_required`, `cancelled`,
`rejected`, `interrupted` ou `failed`. Les résultats en échec comprennent
`reason` et `message` ; `stop_reason` conserve la valeur d'origine du harness.
Les diagnostics du fournisseur et l'utilisation restent sur `turn`.
L'épuisement du quota est `failed` avec la raison `quota_limit`. Un refus
signalé par le harness, comme un filtre de contenu du fournisseur, est `failed`
avec la raison `provider_failure`.
Les fins de harness inconnues sont `failed` avec la raison
`unrecognized_stop_reason`.
Les événements, `mj wait` et le rendu de la transcription partagent cette
classification ; `wait` conserve ses propres codes de sortie.

`command_ended` comprend `owner` (`worker` ou `daemon`), `command_id`,
`command_kind` et `outcome` (`succeeded`, `cancelled`, `rejected` ou `failed`).
Les résultats en échec comprennent `reason` et `message`. Une commande
d'annulation réussie a pour résultat `succeeded` ; sa cible a pour résultat
`cancelled`.
Les résultats de point de contrôle du démon peuvent inclure
`related_command_ids` pour leurs barrières de worker. Un point de contrôle ne
réussit qu'une fois son archive vérifiée et ses métadonnées rendues durables.
La seule libération de la barrière ne prouve pas la réussite du point de
contrôle.

Par exemple, la déconnexion du contrôleur libère une barrière de point de
contrôle du worker :

```json
{"type":"command_ended","data":{"owner":"worker","command_id":"opaque-id","command_kind":"begin_checkpoint","outcome":"cancelled","reason":"controller_disconnected","message":"Checkpoint barrier cancelled because its controller disconnected"}}
```

Les autres raisons comprennent `owner_lost_on_restart`,
`requested_cancellation`, `admission_rejected`, `command_failed`,
`worker_restarted`, `runtime_stopped`, `runtime_failure`, `nonzero_exit`,
`signaled`, `timed_out`, `startup_failed`, `lifecycle_failed`,
`runtime_unavailable`, `checkpoint_failed`, `checkpoint_deferred`,
`controller_restarted` et `provider_failure`.
Les raisons sont des faits structurés ; la formulation des diagnostics et les
préfixes des ID de commande ne sont pas des contrats de classification.

Ce contrat remplace les nouveaux événements `error` génériques. La mise à
niveau préserve les numéros de séquence et les horodatages historiques,
normalise les résultats de tours conservés et expose les anciennes erreurs
génériques sous la forme `legacy_notice` avec `original_type: "error"`. Elle ne
devine pas leur domaine à partir des messages ou des ID. Les workers plus
anciens sans causes terminales typées peuvent aussi produire des avis hérités
jusqu'à leur mise à niveau normale à l'état inactif. Les causes manquantes des
tours historiques valent `legacy_unclassified` et ne sont jamais supposées
inoffensives.
Les nouvelles variantes d'événements stockés nécessitent une migration de base
de données vers l'avant ; les exécutables plus anciens incompatibles ne peuvent
pas accéder à ce stockage mis à niveau.

Les démarrages et les fins de prompts, ainsi que les transitions explicites de
saisie, sont journalisés dans la transaction de projection du relais, y
compris les transitions intermédiaires au sein d'un même lot de projection.
L'activité est remise à partir du snapshot actuel de l'interface après le
rattrapage durable, à chaque connexion et chaque fois qu'elle change. Une
activité intermédiaire brève peut être fusionnée. Les trames d'activité n'ont
pas d'`id` SSE ; leur `seq` JSON est la position durable atteinte par ce flux,
pas un ID unique d'événement d'activité. Plusieurs mises à jour d'activité
peuvent partager cette position. Ne dédupliquez pas l'activité par `seq`.
Seule la dernière activité de chaque session est stockée, sans ajout d'un
historique d'activité.
Les lignes `activity_changed` historiques sont omises du rejeu et supprimées
par lots limités en arrière-plan. Le nettoyage préserve les événements du cycle
de vie et les frontières de séquence ; les pages libérées sont réutilisables
par SQLite sans compactage du fichier de base de données.
Le `details.kind` de l'activité vaut `turn`, `step`, `background`, `idle` ou
`lifecycle`, avec les horodatages de début et d'inactivité disponibles et un
libellé. Une activité inconnue n'a pas de détails.
L'état inactif utilise la classification existante de l'interface : aucun
travail au premier plan ni en arrière-plan. Un silence prolongé ne produit pas
d'état bloqué distinct. Les saisies en attente et les nouvelles tentatives pour
cause de capacité restent des faits distincts.

Pendant qu'un tour ou un appel d'outil est en cours,
`details.last_activity_at_ms` indique quand quelque chose est arrivé du
harness pour la dernière fois. Soustrayez-le de l'heure actuelle pour obtenir
la durée du silence. Mjolnir publie cette valeur et n'agit pas en fonction
d'elle : un tour qui attend un long build est silencieux et en bonne santé, et
terminer un tour sur une supposition détruit un vrai travail. `mj wait` inclut
la durée du silence dans son message `timeout`, et `mj sessions --session`
l'affiche : un orchestrateur peut ainsi décider de continuer à attendre ou
d'appeler `mj interrupt-turn`. Le champ est absent pour une session inactive,
pour une session que le démon ne peut pas voir actuellement, et pour les
workers trop anciens pour signaler l'horloge ACP.

L'historique durable survit à l'arrêt de la session et au redémarrage du démon,
et il est supprimé lorsque sa session est oubliée. L'enregistrement commence
avec cette version ; les anciennes transitions ne sont pas reconstituées. Les
consommateurs doivent enregistrer le dernier ID traité et dédupliquer les ID
rejoués après une reconnexion. L'activité, elle, se resynchronise à partir de
le snapshot actuel lors de la reconnexion et ne promet pas le rejeu des états
intermédiaires. Les lecteurs lents sont mis en mémoire tampon dans des limites
fixes et ne peuvent pas bloquer l'exécution des sessions. Les commentaires de
keepalive ne portent aucun événement applicatif. Un échec de
stockage peut envoyer une trame `stream_error` non numérotée et mettre fin au
flux ; reconnectez-vous à partir du dernier ID traité. La visionneuse web
s'abonne aux mises à jour de snapshot sur `/api/v1/viewer/events`.

```sh
mj events --session SESSION --after-seq 0
mj events --workspace-id WORKSPACE_ID --after-seq 42
mj --workspace WORKSPACE_NAME events
```

`mj events` affiche un événement JSON par ligne. Omettez le curseur pour ne
suivre que les nouveaux événements ; appuyez sur Ctrl-C pour arrêter. Après une
connexion interrompue, redémarrez avec le dernier `seq` affiché comme
`--after-seq`.

## Envoyer des fichiers et répondre aux questions structurées

`PUT /api/v1/sessions/{id}/files?path=input.json` accepte un corps binaire brut
jusqu'à 16 MiB et renvoie `{ "path": "input.json", "bytes": 123 }`.
Le chemin est relatif au répertoire de l'agent, comme pour les lectures de
fichiers : un envoi est donc déposé là où une lecture du même chemin le trouve,
et un `..` s'arrête au même périmètre. Les répertoires parents sont créés. Les
chemins absolus, les chemins qui dépassent le périmètre et les chemins de liens
symboliques sont refusés. Les fichiers existants nécessitent
`overwrite=true` ; la publication est atomique.
Le worker vérifie le nombre d'octets attendu avant la publication : les
transferts interrompus ne peuvent donc pas publier de fichiers tronqués.

La session doit disposer d'un worker actif inactif, sans initialisation, sans
travail en file d'attente ni travail actif en arrière-plan. Le contrôleur
maintient une barrière du worker pendant le transfert, puis la libère sans
créer de point de contrôle. Les transferts ont une échéance de cinq minutes.
Annuler la requête signale au sous-processus de s'arrêter ; le transfert
supervisé conserve sa propriété jusqu'à la fin du sous-processus. Un fichier
complet publié avant l'annulation reste en place. Un worker installé plus
ancien doit être mis à niveau en reprenant la session avant que cette commande
ne soit disponible.

`GET /api/v1/sessions/{id}/elicitations` liste les demandes de saisie
structurée en attente. Elles apparaissent aussi sous la forme
`pending_elicitations` dans le détail de la session. Répondez avec
`POST /api/v1/sessions/{id}/elicitations/{request_id}` et l'un des corps
suivants :

```json
{"action":"accept","content":{"name":"example"}}
```

```json
{"action":"decline"}
```

```json
{"action":"cancel"}
```

Les réponses en texte libre utilisent un formulaire ACP avec un champ de type
chaîne, comme le champ `name` ci-dessus. Les questions à choix et les
approbations de plan utilisent le schéma fourni par le harness ; examinez la
demande en attente avant de construire la réponse. Ces demandes explicites
émettent `input_required`, et leur résolution émet `input_resolved` dans le
flux d'événements. Une question de l'assistant écrite uniquement dans le texte
de la discussion n'est pas une élicitation ACP. Lorsque Jev identifie avec
assurance une telle question pendant un tour au repos, un événement
`input_required` sans `request` précède `turn_ended` ; répondez par un nouveau
prompt plutôt que par l'endpoint de réponse aux élicitations.

La réponse est vérifiée par rapport à la demande réelle, y compris les champs
obligatoires et les choix autorisés, avant d'être transmise. Une transmission
réussie renvoie 202 ; une demande inconnue renvoie 404 et une réponse invalide
renvoie 400.

Ajoutez `"return_on_input": true` à une requête d'attente pour renvoyer
`input_required` avec `pending_elicitations` lorsqu'une réponse structurée est
nécessaire. Cela ne signifie pas que le tour est terminé. Envoyez la réponse,
puis attendez de nouveau. Les attentes ordinaires conservent leur comportement
existant pour les demandes structurées. Un tour terminé avec `awaiting_input`
renvoie `input_required` même sans `return_on_input` ; ses
`pending_elicitations` peuvent être vides.

```sh
mj put-file --session SESSION --path project/input.json ./input.json
mj put-file --session SESSION --path project/input.json --overwrite ./input.json
mj wait --session SESSION --return-on-input --json
mj elicitations --session SESSION --json
mj respond --session SESSION --elicitation REQUEST --response-file answer.json
```

`mj put-file` accepte `-` comme source pour une entrée standard binaire.
`mj respond` accepte une réponse JSON positionnelle ou `-` pour l'entrée
standard. `mj prompt` accepte aussi `--return-on-input`. La CLI se termine
avec succès sur les résultats `input_required`, afin qu'un orchestrateur puisse
répondre et reprendre l'attente.

### Mises à niveau des conteneurs

`GET /api/v1/sessions/{id}/container-upgrade` renvoie l'image actuelle
inspectée, l'image de cible choisie, les identités immuables lorsqu'elles sont
en cache, les chemins de montage conservés et l'avertissement concernant la
couche accessible en écriture. Les dispositions de préservation non prises en
charge renvoient une erreur sans arrêter le worker.

`POST /api/v1/sessions/{id}/container-upgrade` accepte
`{"selection": <the preview>, "acknowledge_writable_layer_loss": true}`. Le
démon revérifie la sélection, rend la demande persistante et renvoie 202. Un
worker occupé termine son travail accepté avant le remplacement ; les demandes
en attente survivent au remplacement du démon. `DELETE` sur le même chemin
annule une demande en attente avant que le remplacement commence. L'état
existant du cycle de vie indique la progression et l'annulation.

`POST /api/v1/sessions/{id}/restart` effectue un redémarrage normal de l'agent
à l'intérieur du conteneur existant, en préservant son système de fichiers. Le
remplacement du conteneur nécessite l'opération de mise à niveau distincte et
sa reconnaissance.


## Autres routes pour les agents et les clients

Tous les chemins ci-dessous sont relatifs à `/api/v1`. Ces routes acceptent l'authentification de l'API décrite plus haut, sauf `/prove`, qui n'est pas authentifiée. Un cookie de visionneuse authentifié est également accepté par le routeur bearer.

| Méthode et chemin | Requête et réponse |
| --- | --- |
| `GET /usage/report` | Paramètres de requête facultatifs `profile`, `hour_start_ms`, `hour_starts_ms` (séparés par des virgules) et `include_suspended` ; renvoie le rapport d'utilisation des sessions. `hour_starts_ms` remplace `hour_start_ms`. Consultez [utilisation et quota](/fr/usage-and-quota/). |
| `GET /sessions/{id}/usage/tree` | Renvoie l'arbre d'utilisation de la session, ou 404 lorsqu'aucune identité comptable n'existe. |
| `GET /sessions/{id}/notices` | Renvoie un tableau des avis d'exécution conservés, y compris les avis de nettoyage après une destruction. |
| `POST /sessions/{id}/events` | Le JSON `{"key":"producer-key","text":"event text","wake":false}` met en file d'attente un événement durable ; renvoie 202 avec `key` et `inserted`. La clé rend les nouvelles tentatives idempotentes. Consultez [GitHub Watch](/fr/github-watch/). |
| `GET /sessions/{id}/subagents` | Renvoie `{"subagents":[...]}`, sans les relecteurs. |
| `POST /sessions/{id}/turn-control` | Soumet en JSON une commande de contrôle du relais prise en charge et publiée par le worker ; les commandes non prises en charge renvoient 400. |
| `GET /sessions/{id}/suspend-preflight` | Requêtes booléennes facultatives `dry_run`, `without_checkpoint`, `history_only` ; renvoie la vérification préalable de la suspension et les blocages. |
| `POST /sessions/{id}/suspend-resolve-blockers` | Résout les blocages éligibles et renvoie le rapport de résolution. |
| `GET /sessions/{id}/working-context` | Renvoie le contexte de travail de la session. |
| `GET /sessions/{id}/git-status` | Renvoie l'état Git de la session. |
| `DELETE /sessions/{id}/container-upgrade` | Annule une mise à niveau de conteneur en cours. |
| `POST /checkpoints/purge-untracked` | Le JSON choisit exactement l'un de `session_id` ou `all` ; `dry_run` affiche un aperçu. Renvoie le rapport de purge. |
| `POST /projects/create` | Le JSON `{"repository":"owner/name","public":false}` crée un dépôt GitHub (privé par défaut) avec la connexion `gh` de l'ordinateur du daemon et l'enregistre comme projet ; un simple `name` utilise le compte de cette connexion. Avec `target_id` et `directory`, fournis ensemble pour une cible bare, le dépôt est plutôt cloné dans ce dossier. Renvoie `repository`, `project` et `directory` ; celui des deux derniers qui ne s'applique pas est null. Une réponse 409 avec le code `github_repository_exists` signifie que le dépôt est déjà sur GitHub ; répétez la requête avec `use_existing` à `true` pour continuer avec lui. Consultez [espaces de travail et bundles](/fr/workspaces-bundles/). |
| `PATCH /workspaces/{id}` | Le JSON `{"name":"new name"}` renomme l'espace de travail ; renvoie 204. |
| `POST /workspaces/{id}/touch` | Marque l'espace de travail comme récemment utilisé ; renvoie 204. |
| `POST /workspaces/{id}/close` | Suspend les sessions membres et ferme l'espace de travail, en renvoyant 204 une fois la fermeture terminée (ou une erreur si la suspension d'une session membre échoue). |
| `DELETE /workspaces/{id}/close` | Annule une fermeture en cours ; renvoie 204. |
| `GET /workspaces/drafts` | Authentification du terminal obligatoire. Renvoie les groupes de brouillons des espaces de travail. |
| `POST /workspaces/{id}/drafts/discard` | Authentification du terminal obligatoire. Le JSON `{"draft_id":null}` abandonne tous les brouillons détachés de l'espace de travail ; fournissez un ID pour n'en abandonner qu'un. Renvoie `{"count":N}`. |
| `GET /drafts/{id}` | Authentification du terminal obligatoire. Renvoie `session_id`, `text` et une `revision` nullable. |
| `PUT /sessions/{id}/terminal-draft` | Authentification du terminal obligatoire. Champs JSON `client_id`, `owner_pid`, `revision` et `draft` ; renvoie 204. |
| `POST /sessions/{id}/read-receipt` | Authentification du terminal obligatoire. Champs JSON `client_id`, `workspace_id` et `through` ; renvoie `{"ordinal":N}`. Consultez [notifications](/fr/notifications/). |
| `GET /profiles/login-errors` | Renvoie les erreurs de connexion des profils. |
| `GET /profiles/{id}/subagent-options` | Requête `model` facultative ; renvoie les options de modèle et d'effort des sous-agents pour un profil. |
| `GET /wiki/search` | Recherche dans l’historique avec les paramètres facultatifs `q` et `limit`. Utilisez `archive_error=true` pour inclure `status.error` en cas d’échec de l’importation de l’archive. |
| `POST /wiki/sync` | Renvoie par défaut l’état de l’importation de l’archive. Utilisez `native=true` pour lancer ou rejoindre une analyse des sessions natives et obtenir son état. Chaque opération a son propre `epoch`. |
| `GET /wiki/sync/watch` | Paramètres de requête obligatoires `epoch` et `after` ; attend l'état de la synchronisation et le renvoie. |
| `GET /wiki/sessions/{id}` | Renvoie les informations de la session indexée, ou 404. |
| `GET /wiki/sessions/{id}/brief` | `max_chars` facultatif ; renvoie `{"markdown":"..."}`. |
| `GET /wiki/sessions/{id}/hits` | `q` obligatoire ; `context_messages` et `per_message_chars` facultatifs ; renvoie les passages correspondants de la transcription. |
| `POST /wiki/sessions/{id}/restore` | Le JSON exige `profile_id` et `target_id` ; `workspace_id`, `project_directory`, `model`, `effort`, `additional_mounts`, `resource_allocation` et `include_registration` sont facultatifs. Renvoie `session_id` et, si demandé, `registered`. `additional_mounts`, `resource_allocation` et `include_registration` nécessitent une authentification directe par l'adresse de bouclage. |
| `GET /prove?nonce=...` | Preuve d'identité non authentifiée : renvoie `{"mac":"..."}` calculé avec le jeton de bouclage. Un nonce invalide ou manquant renvoie 400 ; un jeton de bouclage vide renvoie 404. |
