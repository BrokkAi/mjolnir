---
title: Agent ACP
description: Exécuter Mjolnir comme l'agent auquel parle un programme, afin qu'un client ACP obtienne des sessions gérées sur des cibles locales, conteneur, SSH et EC2.
sourceHash: "5384b83425bd"
---

`mj acp` fait passer Mjolnir pour un agent de code auprès de tout programme qui
parle l'[Agent Client Protocol](https://agentclientprotocol.com/). Le programme
démarre `mj acp` au lieu d'un harness tel que `codex` ou `claude-agent-acp`, et
chaque session qu'il crée est une session Mjolnir : elle s'exécute sur une cible
configurée, apparaît dans `mj sessions` et dans la visionneuse web, est indexée
pour la recherche, et peut être réorientée, faire l'objet de points de contrôle et
être reprise comme n'importe quelle autre.

Cette fonction s'adresse aux programmes qui pilotent eux-mêmes un agent — un
planificateur, un bot ou un éditeur qui accepte une commande d'agent
personnalisée. Si vous pilotez les agents à la main, c'est
l'[interface du terminal](/fr/terminal-surface/) qu'il vous faut.

## Le démarrer

Faites pointer la commande d'agent du programme vers `mj acp` :

```text
mj acp --workspace <name> [--profile <id>] [--target <id>] [--bundle <id>]
       [--on-exit keep|suspend|destroy]
```

| Option | Signification |
| --- | --- |
| `--workspace <name>` | L'espace de travail dans lequel les sessions sont créées. Obligatoire : chaque session se trouve dans un espace de travail que listent le tableau de bord et la visionneuse web. Sans cette option, `mj acp` se termine immédiatement en listant les espaces de travail et la façon d'en créer un (`mj workspaces create <name>`). Un nom qu'aucun espace de travail ne porte est refusé de la même façon au démarrage, en le comparant aux espaces de travail du démon en cours d'exécution ou, quand aucun démon ne s'exécute, aux espaces de travail enregistrés ; aucun démon n'est donc démarré juste pour le refuser. |
| `--profile <id>` | Le [profil](/fr/profiles/) dont le compte et le harness exécutent la session. S'il est omis, votre valeur par défaut enregistrée s'applique. |
| `--target <id>` | La [cible](/fr/targets/) sur laquelle s'exécute la session : cette machine, un conteneur, un hôte SSH ou une instance EC2. Si elle est omise, votre valeur par défaut enregistrée s'applique. |
| `--bundle <id>` | Le [bundle](/fr/workspaces-bundles/) à provisionner sur une cible gérée. Sans bundle, le répertoire de travail que soumet le client devient le projet, ce dont une cible locale a besoin. |
| `--on-exit <policy>` | Ce qu'il advient des sessions créées par ce processus lorsqu'il se termine : `keep` (la valeur par défaut), `suspend` ou `destroy`. Consultez [Quand le programme se termine](#quand-le-programme-se-termine). |

`--workspace` est obligatoire. Les autres options sont facultatives, et une
option omise est résolue de la même façon que `mj new` la résout :

```sh
mj workspaces create editor
mj acp --workspace editor
mj acp --workspace editor --profile codex-work --target builder --bundle product
```

La commande figure dans `mj --help`. Elle se connecte à votre démon et le
démarre s'il ne s'exécute pas ; la première session peut donc prendre un moment,
le temps que le démon démarre. `mj api-info` indique le démon qu'elle a joint.

Pour démarrer le dépôt principal d'un bundle à un commit complet enregistré, sur
une nouvelle branche privée :

```sh
mj acp --workspace town --profile codex-work --target builder --bundle product \
  --at 0123456789abcdef0123456789abcdef01234567 \
  --branch town/run-123
```

`--at` nécessite `--bundle` et extrait toujours le dépôt principal du bundle ;
les autres dépôts utilisent leurs valeurs par défaut. Omettre `--branch` laisse
HEAD détaché. `--base <revision>` définit une autre base de comparaison ; sa
valeur par défaut est `--at`. Sans `--at`, `--branch` nomme une branche
existante à extraire. Consultez le [contrat de création d'une session](/fr/api-reference/#créer-une-session)
pour la sémantique des échecs, des nouvelles tentatives et des accusés de
réception. `session/new` attend la fin de la préparation et signale un échec
avant qu'un prompt puisse s'exécuter. L'ID de session renvoyé en cas de succès
est l'ID de session Mjolnir, utilisable avec le point de terminaison HTTP de la
session pour lire les valeurs `at`, `branch` et `base` conservées. La propriété
et `--on-exit` s'appliquent aussi aux sessions dont la préparation est encore en
cours ou a échoué ; créer une session via HTTP ne permet pas à un autre
adaptateur de s'y rattacher.

## Ce que devient une session

`session/new` crée une session Mjolnir ordinaire et répond avec son id : l'id
que voit le client est donc celui qu'affiche `mj sessions`. Rien dans la session
n'est particulier du fait qu'un programme l'a démarrée : elle est durable, elle
fait l'objet de points de contrôle, elle apparaît dans la visionneuse et sa
transcription peut être recherchée dans l'index des sessions.
[Cycle de vie des sessions](/fr/sessions/) explique comment en explorer, en
suspendre, en reprendre et en exporter une.

La réponse attend que le provisionnement soit terminé et que le worker soit
prêt pour le premier prompt. Un lancement lent de conteneur ou via SSH peut donc
laisser `session/new` en attente pendant plusieurs minutes. Un lancement qui
échoue renvoie une erreur avec l'id de la session et sa cause ; un lancement
toujours en attente après dix minutes renvoie une erreur qui nomme la session à
examiner. Les autres requêtes ACP et les déconnexions du consommateur restent
traitées pendant cette attente.

L'id du client est aussi la seule clé dont il a besoin. Un prompt ne peut
désigner qu'une session créée par le même processus `mj acp` : un client ne peut
donc pas piloter des sessions qui se trouvent simplement dans le même démon.

## Méthodes prises en charge

| Méthode ACP | Ce que fait cet agent |
| --- | --- |
| `initialize` | Répond avec ACP v1 et ne revendique aucune capacité facultative. |
| `session/new` | Crée une session Mjolnir et renvoie son id. |
| `session/prompt` | Exécute un tour, émet la réponse du tour et répond avec une raison d'arrêt. |
| `session/cancel` | Interrompt le tour ; le prompt répond `cancelled`. |
| `session/update` | La seule notification qu'envoie cet agent ; elle transporte le message final du tour sous la forme d'un `agent_message_chunk`. |

Les éléments suivants en sont délibérément exclus :

- **Aucune méthode d'authentification.** La connexion relève du profil sur le
  contrôleur ; exécutez-y `mj login --profile <id>`.
- **Aucune requête `fs/*` ou `terminal/*` vers le client.** L'espace de travail,
  le shell et les fichiers appartiennent au worker propre de la session, sur sa
  cible ; le client n'est donc jamais invité à les fournir — c'est ce qui permet
  l'exécution ailleurs que sur la machine du client.
- **Aucun mode de session ni option de configuration.** Le modèle et l'effort de
  raisonnement ne peuvent pas encore être choisis via cette interface ;
  définissez-les ensuite sur la session depuis une interface capable de les
  modifier.
- **Pas de streaming.** La réponse arrive en un seul message à la fin du tour,
  plutôt que jeton par jeton.

Un prompt fournit son texte. Les pièces jointes et les liens vers des
ressources sont ignorés plutôt que refusés, car un lien vers une ressource
désigne quelque chose dans l'espace de travail où s'exécute déjà la session, et
son agent peut le lire directement. Un prompt qui ne contient aucun texte est
refusé, puisqu'il n'y aurait rien à exécuter.

## Comment un tour se termine

| Le tour | La raison d'arrêt que voit le client |
| --- | --- |
| terminé | `end_turn` |
| annulé par le client, ou interrompu | `cancelled` |
| en échec, limité par le quota, expiré, ou sa session s'est arrêtée | `refusal` |

Seul un tour terminé signale `end_turn`. Un programme qui considère `end_turn`
comme un succès compte là-dessus ; un tour en échec ou limité par le quota n'est
donc jamais déguisé en tour terminé.

Un tour qui s'arrête pour poser une question au client est traité différemment,
car cet adaptateur n'a personne à qui la poser. Mjolnir interrompt le tour et
répond au prompt par une erreur qui nomme la question ; un programme échoue
ainsi de façon visible, avec une raison, au lieu d'attendre une réponse qui ne
viendra jamais.

## Quand le programme se termine

L'adaptateur se termine lorsque le programme ferme son côté du tube. Tout tour
encore en cours est d'abord interrompu, car plus rien ne peut le suivre ni le
réorienter. Ce qu'il advient ensuite des sessions relève de la politique de sortie,
et cette politique couvre chaque session créée par ce processus `mj acp`, quelle
que soit la façon dont ses tours se sont terminés : terminés, refusés, en échec,
annulés ou coupés à la fermeture du tube.

| `--on-exit` | Chaque session est laissée | À utiliser pour |
| --- | --- | --- |
| `keep` (par défaut) | exactement dans l'état où elle était, active sur sa cible | un programme dont une personne assure le suivi des sessions |
| `suspend` | avec un point de contrôle, son worker et sa cible libérés ; `mj resume --session <id>` la fait revenir | un planificateur qui veut conserver ses exécutions sans qu'elles tournent |
| `destroy` | environnement et archive de récupération supprimés ; conversation indexée dans l'index de l'historique ; branche source héritée conservée | un planificateur ponctuel qui tire sa réponse du tour |

Un planificateur ponctuel — qui démarre `mj acp` pour un seul prompt, lit la
réponse et se termine — doit utiliser `destroy`, ou `suspend` si une personne
peut vouloir examiner une exécution plus tard. Avec `keep`, un tel planificateur
laisse derrière chaque exécution une session, un worker et un espace de travail
actifs, et n'a plus aucun id pour les nettoyer une fois l'adaptateur disparu.

`suspend` et `destroy` attendent que le démon ait terminé ; l'adaptateur peut
donc mettre quelques minutes à se terminer après la fermeture du tube : une
suspension commence par enregistrer un point de contrôle de l'espace de travail.
Un programme doit fermer l'entrée standard, puis attendre la fin du processus
plutôt que de le tuer. `SIGTERM`, `SIGINT` et `SIGHUP` appliquent eux aussi la
politique ; `SIGKILL` ne le peut pas, et laisse les sessions comme le ferait
`keep`. Sous `keep`, un signal met fin à l'adaptateur là où il en est, comme
toujours.

`destroy` attend qu'un tour interrompu s'arrête avant de supprimer une session.
Un tour qui ne s'arrête pas dans la minute n'est pas détruit : aucun travail
n'est donc supprimé pendant qu'il est encore en cours d'écriture.

L'adaptateur se termine avec le statut 0 lorsque chaque session a été retirée
comme demandé. Lorsque l'une d'elles ne l'a pas été — le démon a refusé,
l'opération a échoué ou ne s'est pas terminée à temps — l'adaptateur se termine
avec un statut non nul et une erreur sur la sortie d'erreur standard qui nomme
chacune de ces sessions, ce qui s'est mal passé et l'état dans lequel elle a été
laissée. Une suspension est refusée pour un clone dont le push du travail Git
n'est pas vérifié, car le libérer pourrait faire perdre ce travail ;
`mj suspend --session <id> --acknowledge-unpublished-work` le libère une fois
que vous avez vérifié. Une suspension en échec laisse la session active, et une
session qui n'a pas été détruite est toujours là ; dans les deux cas,
`mj sessions --session <id>` l'affiche, et `mj suspend` ou `mj destroy`
réessaie. Une création encore en cours au moment où le programme se termine est
attendue, afin que sa session soit elle aussi retirée ; une création refusée par
le démon n'a produit aucune session, il n'y a donc rien à retirer. Un adaptateur
qui n'a créé aucune session parce que `session/new` a été refusé, par exemple
pour un espace de travail inconnu, se termine avec un statut non nul et affiche
ce refus sur la sortie d'erreur standard. Une requête refusée parvient au
programme sous la forme d'une erreur JSON-RPC dont le `message` est le refus
lui-même.

Les sessions conservées ou suspendues sont durables : un tour interrompu par la
fermeture du tube laisse une session que `mj` peut reprendre, et le travail dont
elle avait enregistré un point de contrôle est toujours là. Consultez
[Durabilité et récupération](/fr/durability/).
