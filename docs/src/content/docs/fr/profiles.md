---
title: Profils et harness
description: Configurer les comptes, les identifiants, les skills, les environnements d'exécution et le suivi des quotas de Codex (y compris Amazon Bedrock et les fournisseurs de modèles personnalisés), Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity et MiniMax Code.
sourceHash: "3a52de13543a"
---

Un profil relie Mjolnir à un harness d'agent de code installé et à un compte.
Créez plusieurs profils pour plusieurs comptes, même lorsqu'ils utilisent le même
harness. Chaque session nouvelle ou reprise choisit un profil ; l'ID du profil est aussi
la ligne affichée dans le volet Profils du tableau de bord.

Les profils pointent vers des répertoires personnels de harness côté contrôleur. Ils n'épinglent ni modèle ni
effort de raisonnement. Choisissez-les pour chaque session avec `/model` et `/effort`, afin que les
choix disponibles puissent provenir du catalogue actuel du fournisseur.

Configurez les sous-agents Mjolnir dans **Paramètres → Sous-agents**. Définissez un modèle et,
lorsqu'il est proposé, un effort pour les tâches **Simple**. **Délicat** est facultatif ; si
vous le définissez, choisissez un modèle plus intelligent ou un effort plus élevé que pour Simple. Délicat
ne peut pas être défini sans Simple. Ces choix s'appliquent à toutes les cibles,
à moins que vous ne sépariez les cibles YOLO, comme décrit ci-dessous.

Les parents utilisent **Simple** pour les tâches bornées qui suivent un seul chemin clair,
comme localiser et cartographier du code, exécuter des commandes exactes de build, de test ou de contrôle,
et de petites modifications mécaniques. Ils utilisent **Délicat** pour une implémentation sur plusieurs fichiers,
même à partir d'une conception arrêtée, les opérations ou dépannages en plusieurs étapes,
les diagnostics ambigus, les choix de conception et le travail à fort risque de bugs subtils.
Lorsque seul **Simple** est configuré, les parents délèguent le travail borné et
se chargent eux-mêmes du travail plus complexe.

**Oracle** est aussi facultatif, et indépendant des deux autres : c'est un conseiller
en lecture seule que l'agent peut consulter. Définissez un modèle
puissant pour les questions en lecture seule sur lesquelles l'agent principal a des doutes ; les sessions
obtiennent alors un outil `ask_oracle`, quel que soit leur choix de délégation. **Créer** et
**Déplacer…** affichent une ligne Oracle lorsqu'un modèle est défini.

Toutes les cibles utilisent les mêmes choix Simple, Délicat et Oracle. Les
choix distincts pour les cibles qui s'exécutent sans approbations
(`[subagents.yolo.*]` et `use_same_on_all_targets`) ont été supprimés : les
anciens fichiers se chargent toujours, ces paramètres sont ignorés et le prochain
enregistrement les retire.

**Créer** et **Déplacer…** proposent **Natifs** (les sous-agents propres au harness),
**Mjolnir** (des enfants que Mjolnir démarre et suit) et **Aucun**. Mjolnir
nécessite un profil Claude, Codex, DSH, OpenCode ou Antigravity et un choix
Simple configuré. Antigravity propose **Mjolnir** et **Aucun** ; les autres
harness proposent les trois.

Sur un profil sans choix mémorisé, **Créer** utilise Mjolnir par défaut
lorsqu'il est disponible. Si Mjolnir n'est pas disponible, il utilise Natifs sur les harness qui ont
leurs propres sous-agents et Aucun sur Antigravity. **Déplacer…** reprend
par défaut le choix de délégation de la session.
OpenCode ne permet pas de réorienter un tour en cours : le rapport d'un enfant atteint donc un parent OpenCode à la
fin de son tour en cours, et non entre ses appels d'outils. Un OpenCode antérieur à 2.2.6
(par exemple dans un conteneur construit à partir d'une image plus ancienne) charge ses outils MCP
peu après sa connexion : le worker retient donc son premier prompt pendant 250 ms.
Avec les approbations configurées, OpenCode demande avant chaque appel `mj-agents`, et le
[gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir) l'examine, comme il examine
chaque appel d'outil OpenCode qui peut atteindre l'extérieur de l'espace de travail.
Les sessions existantes conservent leur politique enregistrée ; laisser inchangé le choix du déplacement
la conserve.

Consultez [Utilisation et quota](/fr/usage-and-quota/) pour le tableau de bord d'utilisation et la planification selon les quotas.

## Utilisation par session

Ouvrez le menu du titre **Profils** du tableau de bord et choisissez **Utilisation par session**,
ou trouvez-la dans la palette de commandes. Chaque session parente affiche son utilisation
enregistrée par modèle et son coût d'API estimé, y compris ceux de ses sous-agents Mjolnir. Les lignes
sont triées par coût total, du plus élevé au plus faible. La comptabilité conservée pour les sous-agents
détruits continue de s'ajouter à leur parent.

L'utilisation des sous-agents natifs de Claude s'ajoute aussi lorsque le pont fournit une
répartition par modèle. Ces chiffres incluent des appels internes comme le compactage.
Les tours enregistrés auparavant qui ont écarté cette répartition ne peuvent pas être ventilés par modèle
rétroactivement.

La liste déroulante des profils commence sur **Tous**. Choisir un profil ne compte que les
tours qui se sont exécutés sur ce profil, où qu'ils se trouvent dans l'arborescence des sous-agents
d'un parent, et les affiche toujours sous le parent. Par exemple, une session Claude
dont les sous-agents se sont exécutés sur `codex2` apparaît sous `codex2` avec le coût des
tours de ces sous-agents. Les parents du profil choisi apparaissent même lorsqu'ils
n'ont aucune utilisation sur la période. Les versions antérieures n'enregistraient pas le profil de chaque tour :
leurs tours sont donc comptés sous le profil qu'avait la session au moment de la
mise à niveau, et l'utilisation des sous-agents détruits avant la mise à niveau n'apparaît que
sous **Tous**. Le graphique affiche les 24 dernières heures d'horloge. Cliquez sur une barre pour sélectionner
une heure, faites un Ctrl-clic pour basculer une heure, un Shift-clic pour sélectionner une plage depuis la
dernière heure cliquée ou Ctrl-cliquée, ou un Ctrl+Shift-clic pour ajouter une plage.
Un Ctrl-clic depuis le graphique complet retire cette heure de la sélection. Les
touches fléchées sélectionnent une heure ; Enter rétablit les 24. Cochez **Inclure les sessions
suspendues** pour inclure les parents inactifs. Le rapport s'actualise toutes les trente
secondes, et **Actualiser** le recharge immédiatement.

Les coûts supposent les tarifs de base standard des jetons d'API, y compris les lectures de cache et les écritures
de cache par défaut, même pour les profils sur abonnement. Ils excluent les outils et les suppléments de vitesse,
de région ou de contexte long. Seuls les tours terminés avec des rapports d'utilisation complets
entrent dans les estimations. Un **+** signale une comptabilité partielle, et **sans tarif**
signale les modèles ou compteurs qui ne peuvent pas être tarifés à partir des informations enregistrées.

## Historique des quotas

Pour le tableau de bord et le choix selon les quotas, consultez [Utilisation et quota](/fr/usage-and-quota/). Les détails de base de données ci-dessous servent à une inspection avancée.

Tant que le démon s'exécute, il enregistre le résultat de chaque actualisation des quotas dans la
table `quota_history` de sa base de données `mj.sqlite3`. Les profils s'actualisent normalement
toutes les dix minutes ; les limites de débit des fournisseurs peuvent allonger l'intervalle. Les sondes manuelles et
les autres sondes demandées y contribuent aussi. L'historique commence avec la première actualisation
après la mise à niveau ; les rapports mis en cache auparavant ne sont pas rétroactivement ajoutés. Les réutilisations
du cache au démarrage n'ajoutent pas d'échantillons. L'historique n'expire pas automatiquement et survit
à la suppression des sessions ou des profils.

Chaque ligne comporte un `id`, un `profile_id`, un `harness`, un horodatage
`sampled_at_epoch_seconds` (secondes Unix UTC, au début de l'actualisation), une
`identity` de configuration hachée et un `body` JSON contenant le rapport de quota
complet. L'identité distingue les changements de la source de quota d'un profil ;
elle n'identifie pas le compte d'abonnement. Des profils qui partagent un compte
peuvent signaler la même allocation. Plusieurs sondes peuvent partager un horodatage ; l'`id`
les distingue.

Le rapport conserve chaque fenêtre, y compris les allocations propres à un modèle, les pourcentages
restants, l'utilisation et les limites signalées, les heures de réinitialisation et les réinitialisations en réserve lorsqu'elles sont
disponibles. Ce sont les relevés de quota normalisés, avant que les données de réinitialisation manquantes ne soient
complétées à partir du cache ou que des fenêtres précédentes ne soient substituées après une sonde
en échec. Les relevés inchangés et les échecs sont aussi conservés. Les valeurs manquantes restent
inconnues ; les profils facturés à l'API et ceux qui ne signalent rien n'ont pas de fenêtres de quota. Un lecteur
de quota peut réutiliser sa propre réponse récente du fournisseur ; l'échantillonnage ne garantit pas
une nouvelle mesure du fournisseur.

Par exemple, ouvrez la base de données avec `sqlite3 -readonly /path/to/mj.sqlite3`
et listez les fenêtres d'un profil :

```sql
SELECT h.id, datetime(h.sampled_at_epoch_seconds, 'unixepoch') AS sampled_utc,
       h.identity, w.value ->> '$.label' AS window,
       w.value ->> '$.model_scope' AS model_scope,
       w.value ->> '$.remaining_percent' AS remaining_percent,
       w.value ->> '$.used' AS used, w.value ->> '$.limit' AS allowance,
       w.value ->> '$.duration_seconds' AS duration_seconds,
       w.value ->> '$.resets_at_epoch_seconds' AS resets_at_epoch_seconds,
       h.body ->> '$.banked_resets' AS banked_resets,
       h.body ->> '$.error' AS error,
       h.body ->> '$.extra' AS note,
       h.body ->> '$.rate_limited_until_epoch_seconds' AS probe_held_until
FROM quota_history h
LEFT JOIN json_each(h.body, '$.windows') w ON true
WHERE h.profile_id = 'codex'
ORDER BY h.sampled_at_epoch_seconds, h.id, w.key;
```

La jointure externe gauche inclut les sondes en échec et les rapports sans fenêtres. Pour une analyse
des coûts, comparez les baisses au sein d'une même identité de configuration, d'une même fenêtre,
d'une même portée de modèle et d'une même période de réinitialisation avec les estimations de coût d'API
d'**Utilisation par session** pour ce profil et cette période. Les allocations courtes et hebdomadaires se chevauchent ; ne les
additionnez pas. Les réinitialisations, l'utilisation des réinitialisations en réserve, les pourcentages arrondis, les écarts entre
échantillons, les rapports de jetons incomplets et l'utilisation du compte en dehors de Mjolnir limitent la
précision. Une réinitialisation entre deux sondes peut masquer de la consommation. L'historique n'enregistre pas
le prix de l'abonnement ni les changements de forfait : fournissez-les séparément. Pour une
période comparable, la remise effective est
`1 - subscription cost / estimated API cost` lorsque le coût d'API estimé est
positif. Estimer un forfait entièrement utilisé à partir d'un quota partiellement utilisé suppose aussi
que la répartition des modèles et la facturation du quota restent comparables.

## Harness pris en charge

| Harness | `kind` | Variable du répertoire personnel | Répertoire personnel habituel | Marqueur d'authentification | Approbations du gardien sur une cible sans isolation |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | `CODEX_HOME` | `~/.codex` | `auth.json`, ou `config.toml` pour un fournisseur à clé d'API | oui |
| Claude Code | `claude` | `CLAUDE_CONFIG_DIR` | `~/.claude` | `.credentials.json` | oui |
| Kimi Code | `kimi` | `KIMI_CODE_HOME` | `~/.kimi-code` | `credentials/kimi-code.json` | oui (gardien de Mjolnir) |
| Grok Build | `grok` | `GROK_HOME` | `~/.grok` | `auth.json` | oui |
| Muse Code | `muse` | `XDG_CONFIG_HOME` (parent du répertoire personnel) | `~/.config/muse` | `auth.json` | oui |
| Muse Code (ACP natif) | `muse-native` | `XDG_CONFIG_HOME` (parent du répertoire personnel) | `~/.config/muse` | `auth.json` | oui (juge d'approbation de Muse) |
| OpenCode | `open-code` | `XDG_CONFIG_HOME` (parent du répertoire personnel) | `~/.config/opencode` | une connexion dans `opencode.db`, ou une clé de fournisseur dans l'environnement | oui (gardien de Mjolnir) |
| DSH | `dsh` | `DSH_ACP_DATA_DIR` | `~/.dsh` | `DEEPSEEK_API_KEY` enregistrée dans DSH, ou dans l'environnement | oui (gardien de Mjolnir) |
| Antigravity | `antigravity` | `MJ_ANTIGRAVITY_HOME` | `~/.gemini` | `antigravity-cli/antigravity-oauth-token` | oui (gardien d'Antigravity) |
| MiniMax Code | `mcode` | `MINIMAX_DATA_DIR` | `~/.minimax` | `MINIMAX_API_KEY` dans l'environnement du profil | oui (gardien de Mjolnir) |

`muse` et `muse-native` pilotent tous deux la même
installation de Muse Code, respectivement via le pont externe `@brokkai/muse-acp` et
via la sous-commande `muse acp` propre à Muse ; ils conservent des profils séparés
et des sessions séparées, et la détection automatique n'ajoute que `muse`. Un
profil dont le `kind` est `mimo`, pour le harness MiMo Code retiré, est ignoré
avec un avertissement au chargement de la configuration et est retiré du fichier au
prochain enregistrement. Codex peut utiliser ses fournisseurs Amazon Bedrock
intégrés ; consultez [Codex sur Amazon Bedrock](#codex-sur-amazon-bedrock). Il peut aussi
s'authentifier avec une clé d'API auprès d'un fournisseur personnalisé ; consultez
[Codex avec un fournisseur personnalisé](#codex-avec-un-fournisseur-personnalisé).

Une session ne s'exécute jamais depuis le répertoire personnel du profil lui-même. Chaque session, sur chaque
cible, y compris un environnement d'exécution bare sur cette machine, s'exécute depuis une copie préparée du
répertoire personnel qui appartient à la session, et la variable du répertoire personnel du harness pointe vers
cette copie. Consultez [Ce que contient le répertoire personnel préparé d'une session](#ce-que-contient-le-répertoire-personnel-préparé-dune-session).

La configuration du premier lancement et **Détecter les profils** vérifient d'abord la variable du répertoire personnel, puis
regardent à l'emplacement habituel. La découverte considère aussi une clé d'API présente dans l'environnement avec lequel Mjolnir
a démarré comme un signe d'installation pour un harness qui s'authentifie
sans connexion, comme `DEEPSEEK_API_KEY` pour DSH. Un répertoire personnel détecté devient le
chemin `home` explicite dans `config.toml` ; les sessions suivantes utilisent ce chemin
configuré.

Kimi Code, OpenCode et DSH n'ont pas de gardien propre. Kimi Code demande
avant d'utiliser des outils selon ses règles d'autorisation, OpenCode demande avant chaque
appel d'outil qui peut atteindre l'extérieur de l'espace de travail (un hook que Mjolnir ajoute avec
les approbations configurées, puisque OpenCode, par défaut, ne demande rien), et DSH
demande avant chaque écriture, chaque commande et chaque appel d'outil MCP autre que ceux de Mjolnir,
mais tous trois exécutent les commandes sur l'hôte sans bac à sable. Sur une cible sans isolation, le
[gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir) répond aux demandes d'autorisation
qui parviennent à Mjolnir depuis n'importe quel harness. Un modèle Jev Wolf Defender local peut
approuver les actions courtes qu'il juge fortement alignées sur votre tâche. Les autres
actions vont au modèle utilitaire direct configuré, ou à une relecture distincte
sur le harness et le modèle de la session lorsqu'aucun n'est configuré. Ces relecteurs
reçoivent des instructions de projet bornées tirées d'`AGENTS.md`. N'importe quel profil peut
[le désactiver](#désactiver-le-gardien-de-mjolnir).
Le gardien natif de Muse est
l'auto-relecture de muse-acp, ou le juge d'approbation propre à Muse sur un profil
`muse-native` ; consultez [Limites des harness](#limites-des-harness).
Les environnements d'exécution de conteneurs et les machines
EC2 exécutent au contraire chaque harness sans contrainte à l'intérieur du périmètre
d'isolation. Consultez
[Cibles](/fr/targets/) et [Limites de sécurité](/fr/security/).

## Antigravity

Mjolnir épingle Antigravity 1.5.31 pour son environnement d'exécution géré. L'exécutable est
`agy` ; une installation déjà présente doit se trouver dans PATH ou à `~/.local/bin/agy` sur
la cible. La découverte des profils vérifie `MJ_ANTIGRAVITY_HOME` et `~/.gemini` ;
utilisez **Se connecter** dans Profils d'agent ou `mj login --profile <profile>` pour vous connecter.
Les sessions utilisent un répertoire personnel préparé, et non directement le répertoire personnel du profil.

Antigravity signale les pools de quota Google pour Gemini, Claude & GPT et, lorsqu'il est
signalé séparément, Argon. Mjolnir choisit le quota selon le pool du
modèle. Définissez `third_party_models = false` sur un profil Antigravity pour exclure
le pool Claude & GPT et ses modèles. Sur les cibles à approbations configurées,
le mode Auto d'Antigravity utilise son propre relecteur pour les commandes qui sortent du bac à sable
de son terminal ; les cibles sans contrainte utilisent son mode qui ignore les autorisations. Consultez
[Limites de sécurité](/fr/security/). Antigravity propose la délégation Mjolnir ou
Aucun, mais pas de choix de sous-agents natifs.

## Codex sur Amazon Bedrock

Codex 0.159.1 inclut les fournisseurs intégrés `amazon-bedrock` et
`amazon-bedrock-runtime`. Sélectionnez-en un directement dans le `config.toml` du répertoire personnel
du profil ; il n'a besoin ni d'une table `[model_providers.<id>]`, ni de `base_url`,
ni de `wire_api`, ni d'une clé d'API. Codex signe les requêtes avec AWS SigV4 en utilisant sa chaîne
d'identifiants AWS, qui peut utiliser des identifiants d'environnement, un profil AWS ou un
rôle d'instance EC2.

Pour GPT-6 Luna via un profil d'inférence Bedrock Runtime, placez ceci dans
`/home/ubuntu/.codex-bedrock/config.toml` :

```toml
model = "global.openai.gpt-6-luna"
model_provider = "amazon-bedrock-runtime"
model_reasoning_effort = "high"

[model_providers.amazon-bedrock-runtime.aws]
region = "us-east-1"
```

`aws.region` est un remplacement facultatif de Codex. Codex peut aussi lire
`AWS_REGION` ou `AWS_DEFAULT_REGION`. Configurez le profil Mjolnir ainsi :

```toml
[profiles.bedrock-luna]
kind = "codex"
home = "/home/ubuntu/.codex-bedrock"

[profiles.bedrock-luna.environment]
AWS_REGION = "us-east-1"
AWS_DEFAULT_REGION = "us-east-1"
```

Mjolnir transmet les entrées d'environnement du profil au harness sur les cibles locales, en conteneur
et distantes. Utilisez `{ from_env = "AWS_PROFILE" }` pour un nom de profil AWS
tiré de l'environnement avec lequel Mjolnir a démarré, ou `{ from_secret = "NAME" }` pour
des clés d'accès AWS ou des jetons de session. Les fichiers de configuration et d'identifiants AWS désignés
par `AWS_CONFIG_FILE` et `AWS_SHARED_CREDENTIALS_FILE` doivent exister sur la cible
où s'exécute Codex. Un rôle d'instance EC2 ne nécessite ni variables de clé ni fichiers
d'identifiants. Pour les sessions Podman sur EC2, réglez la limite de sauts de la réponse des métadonnées d'instance
de l'hôte sur `2` afin que le conteneur puisse atteindre IMDS, et laissez
`AWS_EC2_METADATA_DISABLED` non défini ou à false.

Le compte AWS doit avoir l'accès activé pour le modèle Bedrock et le profil d'inférence
demandés. `mj models --profile bedrock-luna` demande à Codex son
catalogue Bedrock intégré ; Mjolnir n'essaie pas de récupérer `/models` avec une clé
d'API. Si Codex ne signale aucun modèle, la commande l'indique et le `model` configuré
dans `config.toml` reste le modèle par défaut du profil.

### Limiter les identifiants AWS que reçoivent les sessions

Par défaut, les sessions en conteneur et SSH d'un profil Bedrock reçoivent une copie des
identifiants AWS de l'hôte du contrôleur : le code d'une session peut donc faire tout ce que cette
identité peut faire. Pour donner plutôt à chaque session des identifiants limités à un seul rôle IAM,
ajoutez une table au profil. Cela fonctionne aussi bien pour les profils Bedrock de Claude Code que
pour ceux de Codex :

```toml
[profiles.bedrock-luna.aws]
role_arn = "arn:aws:iam::123456789012:role/mj-bedrock-session"
# session_policy = '{"Version":"2012-10-17","Statement":[...]}'
# session_policy_arns = ["arn:aws:iam::aws:policy/AmazonBedrockReadOnly"]
# duration_seconds = 3600
# source_identity = true
```

Mjolnir endosse le rôle (AWS `sts assume-role`) avec la connexion AWS de l'hôte pour
chaque session, nomme la session de rôle `mj-<session id>` afin que CloudTrail indique
quelle session a effectué chaque appel, et installe les identifiants temporaires dans la
session. Il les renouvelle lorsque la moitié de leur durée de vie est écoulée. Les identifiants propres
à l'hôte restent sur le contrôleur.

`session_policy` (JSON en ligne) et `session_policy_arns` (politiques gérées)
restreignent davantage le rôle pour la session ; ils peuvent seulement retirer des autorisations,
jamais en ajouter. Lorsqu'aucun des deux n'est défini, Mjolnir utilise une politique intégrée qui permet
d'invoquer et de lister les modèles Bedrock, et rien d'autre. `duration_seconds`
vaut par défaut la valeur par défaut d'AWS, 3600, et peut aller de 900 jusqu'à la durée maximale
de session du rôle ; AWS refuse les autres valeurs. `source_identity = true` définit aussi
le `SourceIdentity` d'AWS, que la politique de confiance du rôle doit autoriser avec
`sts:SetSourceIdentity`.

La connexion AWS du contrôleur (l'`AWS_PROFILE` du profil, ou celle par défaut) a besoin de
`sts:AssumeRole` sur le rôle, et la politique de confiance du rôle doit nommer cette connexion.
`mj doctor` endosse le rôle une fois pour le vérifier. Si AWS refuse, une nouvelle session
ne démarre pas, avec l'erreur d'AWS et ce qu'il faut changer. Une session en cours d'exécution conserve les
identifiants restreints que Mjolnir a émis jusqu'à leur expiration, et se voit retirer tous les autres identifiants AWS
qu'elle détient (ceux de l'hôte, d'avant l'ajout du rôle) ;
le reste de la synchronisation de la session continue et l'échec est signalé. Vous pouvez aussi retirer la table pour revenir à
la copie des identifiants de l'hôte. Une table qui ne peut pas s'appliquer à une session
n'y a aucun effet : les sessions démarrent sans elle, avec un avis qui nomme la
raison, et `mj doctor` avertit, cible par cible. Les raisons sont un profil qui ne
s'authentifie pas avec la chaîne d'identifiants AWS, une cible locale sans isolation (elle lit les
fichiers AWS propres à l'hôte), une machine EC2 (elle utilise son rôle d'instance) et une cible
ou un profil dont l'environnement définit son propre profil AWS ou ses propres identifiants. Cela ne s'applique qu'aux sessions en conteneur et SSH
qui reçoivent des identifiants synchronisés : les sessions locales sans isolation lisent directement les
fichiers AWS de l'hôte, les sessions EC2 utilisent leur rôle d'instance, et une clé d'API Bedrock
(`AWS_BEARER_TOKEN_BEDROCK`) n'est pas couverte. La table se modifie dans
`config.toml` ; les Paramètres la préservent mais ne proposent pas encore de formulaire pour elle.

## Codex avec un fournisseur personnalisé

Un profil Codex n'est pas obligé de parler à OpenAI. Le `config.toml` propre à Codex
décide du service qu'il utilise, et Mjolnir copie ce fichier tel quel dans le répertoire personnel
préparé du profil. Faites-le pointer vers un autre service qui parle l'API Responses
et le profil s'exécute via le même pont Codex que n'importe quel autre, sans
`mj login` ni OAuth.

Écrivez le fournisseur dans le `config.toml` du répertoire personnel du profil. Cet exemple utilise
le GLM Coding Plan de Z.ai :

```toml
model = "glm-5.3"
model_provider = "zai"
model_reasoning_effort = "high"

[model_providers.zai]
name = "Z.ai coding plan"
base_url = "https://api.z.ai/api/v1"
env_key = "ZAI_API_KEY"
wire_api = "responses"
```

`wire_api` doit valoir `responses` ; Codex ne prend plus en charge la forme
chat-completions. `env_key` nomme la variable d'environnement qui porte la clé d'API. Comme
avec Codex utilisé seul, exporter cette variable suffit : lorsque le profil ne
la définit pas, Mjolnir la lit dans l'environnement avec lequel il a démarré et la transmet
à la session. Le profil n'a besoin de rien d'autre que son répertoire personnel :

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
```

Le démon ne voit que les variables de l'environnement dans lequel il a été démarré :
exportez donc la clé avant d'exécuter `mj`, et exécutez `mj daemon restart` après l'avoir exportée
dans un nouveau shell. Pour conserver plutôt la clé dans un fichier, placez-la dans `secrets.toml`
à côté de `config.toml` et nommez-la dans le profil ; une entrée définie par le profil
l'emporte toujours sur l'environnement :

```toml
[profiles.glm.environment]
ZAI_API_KEY = { from_secret = "ZAI_API_KEY" }
```

Un profil dont la clé n'est définie à aucun de ces endroits ne peut pas démarrer : ses sessions sont
refusées avec une erreur qui nomme le profil, la variable et la façon de la fournir,
et `mj doctor` signale la même chose. Le reste de la configuration, le démon et
tous les autres profils continuent de fonctionner.

Un fournisseur peut aussi intégrer sa clé en ligne sous la forme `experimental_bearer_token`. Mjolnir
lit cette clé de la même façon qu'il lit `env_key` : le profil est authentifié,
le catalogue du fournisseur est récupéré avec la clé en ligne et préparé, le relecteur
du gardien est inscrit, et le fournisseur peut servir le travail de quota et le travail utilitaire. Préférez
`env_key`, car la forme en ligne écrit la clé dans le `config.toml` du profil,
qui est copié dans chaque répertoire personnel préparé et voyage avec la
configuration.

Ce qui change pour un tel profil :

- **Aucune connexion.** `mj login` indique que le profil s'authentifie avec sa clé
  d'API et se termine avec un code non nul. Le profil est considéré comme configuré dès que son
  `config.toml` Codex existe : `mj doctor` le signale donc comme authentifié, sans ligne de
  correction. Il n'y a aucun fichier d'identifiants à faire expirer, actualiser ou synchroniser dans
  une session en cours d'exécution.
- **Les modèles viennent du fournisseur.** Mjolnir récupère le catalogue de modèles du fournisseur
  depuis `{base_url}/models` avant chaque lancement et le prépare sous la forme de `models.json`
  à côté du `config.toml` préparé. Sans lui, Codex proposerait les noms de modèles intégrés
  d'OpenAI et les enverrait à votre fournisseur. Si le fournisseur est injoignable, le
  dernier catalogue que Mjolnir a récupéré pour le profil est préparé à la place. Si
  `config.toml` définit `model_catalog_json`, Mjolnir ignore le fichier qu'il désigne et
  fait pointer la configuration préparée vers son propre catalogue ; votre fichier n'est jamais
  modifié. Utilisez `models.json` pour façonner le catalogue.
- **Les relectures du gardien s'exécutent sur le modèle flash le plus récent** que liste le catalogue. Mjolnir
  inscrit ce choix sur chaque entrée du catalogue, afin qu'un modèle de session lourd ne soit
  pas aussi son propre relecteur. Lorsque le catalogue ne liste aucun modèle flash, Codex relit
  avec le modèle de la session. Modifiez ce choix avec
  [`guardian_review_model`](#choisir-le-modèle-de-relecture-du-gardien).
- **Le catalogue reste dans le répertoire personnel préparé.** Comme toute session, la session
  s'exécute depuis une copie préparée du répertoire personnel du profil : le catalogue généré n'atterrit donc jamais
  dans votre propre répertoire Codex.
- **Le quota** est signalé pour les hôtes Z.ai (`api.z.ai`) et Zhipu (`open.bigmodel.cn`),
  qui publient les fenêtres du Coding Plan. Un fournisseur sur n'importe quel autre hôte,
  comme DeepSeek, est facturé à l'usage : son profil affiche donc `API` dans la colonne
  du quota et compte comme entièrement disponible lors du classement des profils de sous-agents.
- **L'inférence utilitaire dépend du fournisseur.** Les profils Z.ai ne peuvent pas fournir
  le compactage de transcription propre à Mjolnir. Les profils DeepSeek le peuvent, en utilisant leur
  endpoint chat-completions ; consultez [Durabilité et récupération](/fr/durability/).

### Fournisseurs qui servent une simple liste de modèles

Certains fournisseurs répondent à `GET {base_url}/models` avec le format de catalogue propre à Codex,
`{"models": [...]}`, qui porte une description complète de chaque modèle. Z.ai est l'un
d'eux. La plupart des fournisseurs compatibles OpenAI répondent au contraire avec la simple
liste d'OpenAI, `{"object": "list", "data": [{"id": "..."}]}`, qui ne porte que les identifiants
des modèles. DeepSeek fait partie de ceux-là :

```toml
model = "deepseek-flash"
model_provider = "deepseek"
model_reasoning_effort = "high"

[model_providers.deepseek]
name = "DeepSeek"
base_url = "https://api.deepseek.com/v1"
env_key = "DEEPSEEK_API_KEY"
wire_api = "responses"
```

Mjolnir accepte les deux formes. Pour une simple liste, il construit une entrée de catalogue par identifiant
avec des valeurs par défaut prudentes : une fenêtre de contexte de 128 000 jetons, l'outil shell simple
et aucun niveau de raisonnement, de sorte qu'une session sur un tel modèle ne propose aucun choix d'effort
plutôt que d'en proposer un que le fournisseur refuserait. Les modèles DeepSeek V4
(`deepseek-v4-*`) obtiennent au contraire leur fenêtre de 1 000 000 de jetons et se compactent
automatiquement à 800 000 jetons, le même seuil que celui qu'utilise le harness propre à DeepSeek.

Le suivi des quotas est distinct du catalogue et ne couvre que les hôtes Z.ai (`api.z.ai`) et
Zhipu (`open.bigmodel.cn`). Un profil sur n'importe quel autre fournisseur, comme
DeepSeek, affiche `API` dans la colonne du quota, car il est facturé à l'usage plutôt
que par une fenêtre d'abonnement. Les sessions qui l'utilisent s'exécutent normalement.

Un profil DeepSeek peut aussi fournir l'inférence utilitaire pour le travail propre à Mjolnir,
comme le compactage de transcription. Il a la priorité la plus basse pour ce travail et
utilise le modèle `deepseek-*flash*` le plus récent du catalogue fusionné. Un profil Z.ai (GLM)
ne fournit pas d'inférence utilitaire. Consultez
[Durabilité et récupération](/fr/durability/).

### Affiner le catalogue avec votre propre `models.json`

Placez un `models.json` dans le répertoire personnel du profil pour corriger ou compléter ce que le fournisseur
annonce. Il utilise le format de catalogue de Codex. Chaque entrée est associée au catalogue
récupéré par son `slug` ; les champs que vous écrivez remplacent ceux de l'entrée récupérée et
tous les autres champs sont conservés. Un `slug` que le fournisseur n'a pas listé est ajouté au
catalogue. Par exemple, pour donner au modèle de raisonnement de DeepSeek ses deux niveaux d'effort :

```json
{
  "models": [
    {
      "slug": "deepseek-v4-pro",
      "supported_reasoning_levels": ["low", "high"]
    }
  ]
}
```

Mjolnir fusionne ce fichier dans le catalogue récupéré à chaque lancement et écrit
le résultat fusionné comme `models.json` préparé. Votre propre fichier n'est jamais modifié.
Une clé `model_catalog_json` dans le `config.toml` de Codex est ignorée : la configuration
préparée pointe à la place vers le catalogue de Mjolnir, de sorte que la clé n'atteint jamais
une cible sous la forme d'un chemin vers votre propre répertoire personnel.

### Choisir le modèle de relecture du gardien

Définissez `guardian_review_model` sur le profil pour décider quel modèle relit une
action escaladée :

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
guardian_review_model = "glm-5.3"
```

Les valeurs acceptées sont :

- `newest-flash`, la valeur par défaut lorsque le paramètre est absent : c'est le modèle flash le plus récent
  du catalogue fusionné qui relit. Les versions se comparent numériquement : `glm-5.10-flash`
  est donc plus récent que `glm-5.3-flash`.
- `session` : rien n'est inscrit, si bien que Codex relit avec le modèle qu'exécute la
  session, quel qu'il soit. Cela coûte plus cher et c'est le paramètre à choisir lorsque le
  petit modèle d'un fournisseur relit mal, par exemple en refusant des actions anodines.
- N'importe quel slug de modèle du catalogue fusionné, comme `glm-5.3` ci-dessus. Un slug que le
  catalogue ne liste pas fait échouer le lancement avec une erreur qui nomme ce slug et les
  slugs que le catalogue liste, plutôt que de relire discrètement avec autre chose.

Le paramètre ne s'applique qu'à un profil Codex doté d'un fournisseur personnalisé, car
Mjolnir ne génère un catalogue que pour ceux-là. Le définir sur un autre profil est une
erreur de configuration.

## Limiter les modèles proposés par un profil

Certains harness annoncent de très grands catalogues. OpenCode avec une clé OpenRouter
liste plusieurs centaines de modèles, et tous apparaissent dans les sélecteurs de modèle des sessions,
les choix de sous-agents, les emplacements de relecture et Configurer automatiquement. OpenCode ignore la
`whitelist` et la `blacklist` de ses propres fournisseurs : Mjolnir a donc sa propre liste. Définissez `models`
sur le profil avec les valeurs de modèle exactes que vous voulez proposer :

```toml
[profiles.ds8bit]
kind = "open-code"
home = "/home/me/.opencode-ds8bit"
models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]
```

`mj models --profile ds8bit --unrestricted` affiche toutes les valeurs que le profil
annonce, sans tenir compte de `models`. Sans `--unrestricted`, `mj models` affiche ce que
Mjolnir propose. Un profil sans `models`, ou avec une liste vide, propose
tout ce qu'il annonce. Vous pouvez aussi modifier la liste dans les Paramètres, sous
**Modèles proposés** du profil.

Le modèle actuel du profil reste proposé même lorsque `models` l'omet, afin qu'une
session n'exécute jamais un modèle que son sélecteur masque. Les modifications de `models` prennent effet
sans redécouvrir le catalogue du profil. Un brouillon des Paramètres qui ne modifie
que `models` affiche la liste enregistrée dans ses sélecteurs jusqu'à l'enregistrement.

`mj doctor` avertit lorsqu'un profil activé annonce plus de 50 modèles et n'a
pas de liste `models`, et indique la ligne à ajouter. Il avertit aussi des entrées que le
profil n'annonce pas et d'un modèle actuel hors de la liste. La vérification
lit le catalogue auprès d'un démon en cours d'exécution ; sans démon, ou tant que la découverte est
encore en cours, elle indique « Non vérifié » et n'échoue pas.

## Choisir le mode d'autorisation de Claude

Sur un environnement d'exécution qui conserve les approbations configurées (un environnement d'exécution bare sur cette machine,
ou sur une machine SSH avec `permissions = "guardian"`), les sessions Claude s'exécutent par défaut dans
le mode Auto de Claude Code : le classifieur propre à Claude approuve ou refuse
chaque action, sans vous demander. Définissez `claude_permission_mode` sur un profil
Claude pour choisir un autre mode pour ses nouvelles sessions :

```toml
[profiles.claude]
kind = "claude"
home = "/home/me/.claude"
claude_permission_mode = "manual"
```

| Valeur | Mode de Claude Code | Comportement |
| --- | --- | --- |
| `auto` (par défaut) | Auto | Le classifieur de Claude décide de chaque action. |
| `accept-edits` | Accept edits | Les modifications de fichiers s'exécutent ; toute autre action vous est demandée. |
| `manual` | Manual (`default`) | Toute action qui nécessite une autorisation vous est demandée. |

Vous pouvez aussi le définir dans les Paramètres, sous **Mode d'autorisation de
Claude** du profil Claude. Chaque session que le profil lance choisit le mode à son
ouverture, y compris lorsqu'une session existante reprend : un changement s'applique donc à partir du
prochain lancement. Les environnements d'exécution qui autorisent toutes les actions (les conteneurs, les machines EC2 et les
machines SSH avec `permissions = "yolo"`) exécutent toujours Claude avec
`bypassPermissions`, quel que soit ce paramètre. Le paramètre ne s'applique qu'à un
profil Claude ; le définir sur un autre profil est une erreur de configuration.

## Désactiver le gardien de Mjolnir

Sur un environnement d'exécution qui conserve les approbations configurées, le
[gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir) répond aux demandes
d'autorisation qui parviennent à Mjolnir depuis n'importe quel harness, et vous demande lorsqu'il ne peut pas
trancher. Pour répondre vous-même aux demandes en attente, définissez
`mjolnir_guardian = false` sur le profil :

```toml
[profiles.opencode]
kind = "open-code"
home = "/home/me/.config/opencode"
mjolnir_guardian = false
```

Le harness demande toujours avant les mêmes actions, et chaque demande ouvre
le formulaire d'autorisation de Mjolnir. Vous pouvez aussi désactiver **Gardien de Mjolnir** dans
les Paramètres, sur la page du profil. Chaque session que le profil lance lit le
paramètre à son démarrage, y compris lorsqu'une session existante reprend : un
changement s'applique donc à partir du prochain lancement. Le paramètre est disponible sur tous les
profils. Le harness continue d'appliquer ses propres règles d'approbation et son relecteur
natif. Les environnements d'exécution sans contrainte contournent le gardien de Mjolnir.

Le paramètre de premier niveau `[guardian].enabled` doit aussi être activé pour que les relectures
du gardien du profil s'exécutent. Le définir à `false` désactive le gardien globalement.

## Fichiers de profil Codex

Codex lit des fichiers de profil à côté de son `config.toml` : `codex -p ds` superpose
`$CODEX_HOME/ds.config.toml` à `config.toml`. Mjolnir propose chacun de ces fichiers
comme un profil à part entière : vous le choisissez donc lorsque vous créez une session, à l'étape
**Profil** ou avec `mj new --profile codex-ds`.

Lancer `mj` détecte ces fichiers. Pour chaque `<name>.config.toml` d'un répertoire personnel Codex
détecté, il ajoute un profil nommé `codex-<name>` qui utilise le même répertoire personnel avec
`codex_profile` défini. Vous pouvez aussi en écrire un vous-même :

```toml
[profiles.codex-ds]
kind = "codex"
home = "/home/me/.codex"
codex_profile = "ds"
```

Le pont par lequel Mjolnir exécute Codex démarre `codex app-server`, qui refuse
`--profile`. Mjolnir superpose donc lui-même le fichier, comme le fait Codex. Les tables fusionnent
clé par clé à toutes les profondeurs, et toute autre valeur du fichier de profil remplace
celle de `config.toml`. Le résultat fusionné est écrit dans le `config.toml`
préparé de chaque session. Vos propres fichiers ne sont jamais modifiés.

Tout ce que Mjolnir lit dans la configuration de Codex utilise le résultat fusionné : le
fournisseur de modèles, la façon dont le profil s'authentifie, le catalogue de modèles du fournisseur,
le quota et le modèle par défaut. Un `ds.config.toml` qui fait passer
`model_provider` à un [fournisseur personnalisé](#codex-avec-un-fournisseur-personnalisé) obtient
le catalogue et la gestion de clé de ce fournisseur, tandis que le profil `codex` ordinaire conserve
les siens.

Le nom doit être composé de lettres ASCII, de chiffres, de `-` ou de `_`, comme l'exige `codex -p`.
Lorsque le fichier nommé est absent ou ne s'analyse pas, le profil est inutilisable, et
`mj doctor` ainsi que chaque lancement le signalent. Codex lui-même s'exécuterait discrètement sans le
fichier.

## Configurer un profil

La forme minimale est :

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
```

Les profils sont activés par défaut. Définissez `enabled = false` pour conserver la configuration
d'un profil sans permettre à Mjolnir de le choisir ou de le sonder :

```toml
[profiles.codex-standby]
enabled = false
kind = "codex"
home = "/home/me/.codex-standby"
```

Un profil désactivé est omis des choix de création, de reprise, de déplacement, de relecture, de connexion, d'importation,
de quota et de modèle utilitaire. Les sessions qui s'exécutent déjà sous ce profil
continuent de fonctionner. Réactivez-le avant de démarrer un nouveau travail avec lui.

Les sélecteurs de nouvelle session et de reprise omettent aussi un profil qui n'est pas présent :
un profil à partir duquel un harness ne peut pas démarrer (par exemple, sa clé d'API n'est pas définie), ou un profil
dont l'agent a disparu, c'est-à-dire dont le répertoire personnel n'existe plus et dont la
commande n'est pas dans `PATH`. Le sélecteur le nomme sous la liste, avec la raison
et la correction. Mjolnir vérifie au démarrage du tableau de bord et à chaque ouverture d'un sélecteur,
et le profil revient dès qu'une vérification le retrouve. Chaque vérification
ajoute aussi un profil pour un agent installé depuis l'écriture de la
configuration.

Des réglages facultatifs d'environnement et de compactage sont utiles pour les installations de cible
non standard :

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
context_window_bytes = 131072

[profiles.codex-work.environment]
PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
PROVIDER_SETTING = "value"
```

`home` ne doit pas être vide ; utilisez un chemin absolu côté contrôleur. Les clés
d'environnement ne peuvent pas être vides ni contenir `=`, et la variable du répertoire personnel propre au harness ne peut pas
y être remplacée. `context_window_bytes`, lorsqu'il est présent, doit valoir au moins
32768. C'est un budget d'octets prudent, utilisé lorsque Mjolnir doit compacter une
transcription d'un harness à l'autre ; ce n'est pas une affirmation sur les jetons du modèle.

Pour la table complète des champs et des règles de validation, consultez la
[référence de configuration](/fr/configuration/).

Un profil Codex qui se connecte avec ChatGPT n'obtient jamais de clé d'API. Mjolnir
retire `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` et
`OPENAI_BASE_URL` de l'environnement de son harness sur chaque cible, où qu'elles aient
été définies : dans les paramètres du profil ou de la cible, dans le profil de shell de la cible, ou
dans une image de conteneur. Sinon, Codex pourrait utiliser la clé à la place de la connexion.
Le journal du worker indique quand il en a retiré une. Un profil se connecte avec ChatGPT, sauf si
son `config.toml` nomme un fournisseur de modèles personnalisé ou si son `auth.json` enregistre
`"auth_mode": "apikey"`. Ces profils conservent les variables.

### Découverte du PATH

Sur chaque environnement d'exécution bare, que ce soit sur cette machine, une machine SSH ou une machine
EC2, chaque worker effectue une sonde bornée du shell du compte et
le démarre comme le fait un terminal : en tant que shell de connexion interactif (`zsh -l -i`
pour zsh, `bash -l -i` pour bash, et `argv[0]` de connexion avec `-i` pour tcsh ou csh).
La sonde part d'un environnement vidé : ainsi,
rien de ce qu'a exporté le processus qui a lancé Mjolnir ne fuit dans la session, mais
elle lit les mêmes fichiers de démarrage qu'un terminal. Les outils qu'un gestionnaire de versions
ajoute à `PATH` — nvm, pyenv, asdf, mise, volta, sdkman ou Homebrew sous Linux —
sont donc visibles par les sessions sans configuration supplémentaire.

Les alias et les fonctions du shell ne sont pas des variables d'environnement : ils n'atteignent donc jamais
une session. Un `PATH` explicite dans `[profiles.<id>.environment]` l'emporte sur la
sonde. Les commandes shell `!` demandées par l'agent sont différentes : elles s'exécutent volontairement
via `bash -lc` dans l'environnement de connexion de l'utilisateur de la session.

Les modifications de la configuration du profil prennent effet après le redémarrage du worker ou la
reprise de la session. La réconciliation des identifiants et des skills a son propre chemin de synchronisation
en direct, décrit ci-dessous.

## Se connecter

Le parcours guidé **Configurer un agent géré** crée un répertoire personnel de profil sous
`<config dir>/profiles/<profile-id>/<harness>`, où `<config dir>` est
`~/.config/mjolnir` sous Linux ou le chemin indiqué dans `MJ_CONFIG_DIR`. Ces répertoires personnels
appartiennent à Mjolnir : son harness épinglé peut donc créer ou migrer la connexion en toute sécurité
sans toucher à une installation d'agent existante. Le même parcours est disponible
depuis l'accueil du premier lancement lorsqu'aucun agent installé n'a été trouvé.

Pour Muse, configurez `kind = "muse"` et un répertoire personnel se terminant par `muse`, par exemple
`home = "/home/me/.config/muse"` ou `/home/me/accounts/work/muse`. Utilisez
`kind = "muse-native"` avec le même répertoire personnel pour exécuter le serveur ACP `muse acp` propre à Muse
au lieu du pont externe `muse-acp`. La découverte
utilise `$XDG_CONFIG_HOME/muse` lorsqu'il est défini. Mjolnir donne à chaque session une copie
privée de la configuration et stocke l'historique natif sous l'arborescence `.data/muse/` de cette copie,
y compris sur un environnement d'exécution bare sur cette machine. Ne remplacez pas `XDG_CONFIG_HOME` ni
`XDG_DATA_HOME` dans l'environnement du profil.

Pour OpenCode, configurez `kind = "open-code"` et un répertoire personnel se terminant par `opencode`,
par exemple `home = "/home/me/.config/opencode"` ou
`/home/me/accounts/work/opencode`. La découverte utilise `$XDG_CONFIG_HOME/opencode`
lorsqu'il est défini. OpenCode 2 conserve ses connexions dans sa base de données, `opencode.db`, dans son
répertoire de données : `$XDG_DATA_HOME/opencode` (ou `~/.local/share/opencode`) pour
votre propre `~/.config/opencode`, et `<home>/.data/opencode` pour tout autre répertoire personnel.
Cette base de données contient aussi toutes les sessions OpenCode : Mjolnir n'en lit donc que les
connexions, en lecture seule. Une connexion OpenCode 1 dans `auth.json`, dans le répertoire de
données ou sous `<home>/.data/opencode` où Mjolnir la conservait pour OpenCode
1, atteint toujours les sessions jusqu'à ce qu'OpenCode 2 reprenne ce répertoire, de la même façon que
la mise à niveau propre à OpenCode 2 la reprend. Mjolnir donne à chaque session une copie privée de la configuration
avec ces connexions, que la session importe à son démarrage, et conserve la
base de données propre à la session sous l'arborescence `.data/opencode/` de cette copie, y compris sur
un environnement d'exécution bare sur cette machine. Une connexion que vous ajoutez, modifiez ou supprimez atteint
les sessions en cours d'exécution en une minute environ : chacune recharge sa session OpenCode
dès qu'elle est inactive, jamais pendant un tour, et poursuit la même conversation.
Les connexions ne viennent que du profil ; une connexion faite dans une session dure jusqu'au
prochain rechargement de cette session. Les points de contrôle conservent la base de données de la session sans ses connexions. Ne
remplacez pas `XDG_CONFIG_HOME` ni `XDG_DATA_HOME` dans l'environnement du profil.

OpenCode se connecte aussi à un fournisseur à partir d'une clé présente dans son environnement, comme
`DEEPSEEK_API_KEY` ou `OPENROUTER_API_KEY`, sans aucune connexion. Comme avec
OpenCode utilisé seul, exporter la clé suffit : lorsque le profil ne la définit pas,
Mjolnir lit chaque clé de fournisseur que l'OpenCode épinglé lit dans
l'environnement avec lequel il a démarré et la transmet à la session, ainsi que les
variables qu'un fournisseur de votre `opencode.json` ou `opencode.jsonc` liste sous
`env` et toute variable que ce fichier substitue sous la forme `{env:NAME}`. Une connexion enregistrée
l'emporte sur une clé pour le même fournisseur, comme dans OpenCode. Exportez la clé
avant d'exécuter `mj`, et exécutez `mj daemon restart` après en avoir exporté une nouvelle ;
`mj doctor` nomme les clés qu'utilise un profil.

Mjolnir copie tel quel l'`opencode.json` du profil dans chaque session et ajoute
ses propres règles d'autorisation par-dessus : tout paramètre OpenCode qu'il contient s'applique donc ; avec
les approbations configurées, le
[hook du gardien de Mjolnir](/fr/security/#la-politique-dexécution-est-choisie-par-lenvironnement-dexécution)
fait aussi demander une action que vos règles autorisent, lorsqu'elle peut atteindre l'extérieur de
l'espace de travail. Par exemple, pour définir un
modèle par défaut et envoyer toutes les requêtes OpenRouter de ce modèle à un seul fournisseur, sans
repli sur d'autres :

```json
{
  "model": "openrouter/deepseek/deepseek-v4.1-flash-1017",
  "provider": {
    "openrouter": {
      "models": {
        "deepseek/deepseek-v4.1-flash-1017": {
          "options": {
            "provider": { "only": ["morph"], "allow_fallbacks": false }
          }
        }
      }
    }
  }
}
```

L'objet `provider` sous `options` est la préférence de routage des fournisseurs d'OpenRouter,
envoyée avec chaque requête. Les noms de fournisseurs sont les étiquettes d'endpoint que
liste `https://openrouter.ai/api/v1/models/<model>/endpoints`, comme
`morph` pour `morph/fp8`.

Pour DSH, configurez `kind = "dsh"`, par exemple avec
`home = "/home/me/.dsh"`. La détection accepte la CLI `dsh` propre à DeepSeek, son
répertoire personnel `~/.dsh`, ou `DEEPSEEK_API_KEY` dans l'environnement avec lequel Mjolnir a démarré :
une clé seule suffit donc pour qu'un profil soit proposé. DSH exécute
[dsh-acp](https://github.com/BrokkAi/dsh-acp) 0.8.4 de BrokkAi, qui sert l'environnement d'exécution
officiel épinglé de DSH via ACP. DSH détient les appels aux modèles, la boucle de l'agent, les outils,
les autorisations, les clients MCP, la persistance des sessions et les plugins ; dsh-acp détient le
protocole ACP et la projection de relecture. Ce n'est pas le harness DeepSeek que les versions antérieures
proposaient sous `kind = "deepseek"` ; ce kind échoue toujours au chargement. Le
répertoire personnel du profil est `DSH_ACP_DATA_DIR` ; Mjolnir place le répertoire personnel natif de DSH dans son
sous-répertoire `dsh-home/`. Le répertoire personnel du profil contient un `AGENTS.md` facultatif,
la projection de session de dsh-acp et cet état natif de DSH. dsh-acp lit lui-même
`AGENTS.md` depuis le répertoire de données, le répertoire de travail de la session et
chaque racine d'espace de travail supplémentaire. Un `AGENTS.md` existant doit être un fichier ordinaire
UTF-8 d'au plus 1 MiB. Mjolnir vérifie le fichier préparé du répertoire de données,
y compris les notes qu'il ajoute pour décrire l'environnement d'une session en conteneur ou EC2,
et refuse de démarrer une session dont le fichier enfreint l'une de ces
règles. Le refus indique quelle règle et de combien, et `mj doctor` signale le
fichier propre au profil de la même façon. Rien ne crée automatiquement le répertoire personnel, et
il est facultatif : une session prépare son propre répertoire personnel, qui démarre simplement sans
`AGENTS.md`. Créez `~/.dsh` lorsque vous voulez y conserver des instructions ou déplacer
le profil ; `mj doctor` le signale comme absent tant que vous ne l'avez pas fait. Mjolnir prépare ses
instructions sous la forme de l'`AGENTS.md` du répertoire de données et vide
`DSH_ACP_SYSTEM_PROMPT` afin qu'un shell de connexion de la cible ne puisse pas ajouter un prompt en double.
Le fichier préparé est l'`AGENTS.md` propre au profil, plus toutes les indications que Mjolnir ajoute
pour la session : une note sur l'environnement jetable sur les cibles en conteneur et EC2,
des notes sur le stockage du conteneur et des instructions de sous-agents lorsque la délégation à des sous-agents
s'applique. Sur une cible bare locale ou SSH sans aucun de ces éléments, c'est le fichier du profil
inchangé.

DSH s'authentifie avec une clé d'API DeepSeek, `DEEPSEEK_API_KEY`. Mjolnir utilise
la première des sources suivantes qui en contient une :

1. La clé enregistrée dans DSH lui-même, sous `refs` dans `.credentials.yaml` du
   répertoire personnel du profil (le répertoire personnel propre à DSH, `~/.dsh` par défaut), telle que l'écrivent les
   paramètres Models de DSH. DSH refuse ce fichier lorsqu'un autre utilisateur peut le lire :
   Mjolnir ignore alors sa clé, passe à la source suivante et nomme le
   fichier (faites-lui un `chmod 600`) lorsqu'aucune source n'a de clé.
2. `DEEPSEEK_API_KEY` dans l'environnement avec lequel Mjolnir a démarré.
3. `DEEPSEEK_API_KEY` dans `.env` dans le répertoire personnel du profil.
4. L'`environment` du profil, par exemple depuis `secrets.toml` :

```toml
[profiles.dsh]
kind = "dsh"
home = "/home/me/.dsh"

[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
```

Lorsque la détection ajoute un profil DSH et que le `secrets.toml` situé à côté de `config.toml`
définit `DEEPSEEK_API_KEY`, elle écrit cette entrée `environment` pour vous.

Les trois premières sont les emplacements que lit DSH : une session utilise donc la clé qu'utilise
`dsh` lui-même. Une connexion à un compte DeepSeek n'est pas une clé d'API : dsh-acp ne peut pas l'envoyer,
si bien qu'un DSH connecté mais qui ne détient aucune clé est refusé pour cette raison.

Il n'y a pas de connexion interactive, et `mj login` refuse le profil. Un profil
sans clé ne peut pas démarrer ; la session refusée et `mj doctor` indiquent comment
la fournir. D'autres paramètres de dsh-acp peuvent aller dans `environment` :
`DEEPSEEK_BASE_URL` (par défaut `https://api.deepseek.com`), `DEEPSEEK_MODEL`
(par défaut `deepseek-flash`) et `DSH_ACP_MODELS` (par défaut
`deepseek-flash,deepseek-v4-pro`). Mjolnir détient `DSH_ACP_DATA_DIR` (définissez plutôt `home`),
`DSH_ACP_DSH_HOME` (l'état natif se trouve sous le répertoire personnel du profil),
`DSH_ACP_SYSTEM_PROMPT` (placez plutôt les instructions dans `AGENTS.md` dans le répertoire personnel
du profil) et `DSH_ACP_PERMISSION_MODE` (c'est le mode d'autorisation de la cible qui en décide).
Un profil qui définit l'une de ces variables dans `environment` échoue au chargement.

Exécutez :

```console
mj login --profile codex-work
```

Vous pouvez aussi vous connecter sans quitter le tableau de bord : appuyez sur `prefix+s` pour ouvrir
les Paramètres, choisissez **Profils d'agent**, sélectionnez un profil et choisissez **Se connecter**. Mjolnir
confie le terminal au même parcours de connexion et reprend le tableau de bord lorsque celui-ci
se termine. La liste Profils d'agent affiche l'état de chaque profil enregistré à côté de lui —
`signed in`, `signed out`, `credential expired`, ou les cas de clé d'API et sans
connexion — afin qu'un profil déconnecté soit visible avant qu'une session n'échoue. Lorsque Mjolnir
ne peut pas inspecter une connexion, la ligne en indique plutôt la raison (par exemple, l'élément du
trousseau macOS de Claude Code). `credential expired` signifie que le harness a enregistré une
expiration du jeton d'accès qui est passée ;
certains harness l'actualisent automatiquement au tour suivant. L'état est une sonde locale
des identifiants, et non une vérification en direct auprès du fournisseur : un jeton révoqué par le fournisseur
affiche donc toujours `signed in` jusqu'à ce qu'un tour échoue. Le bouton est
disponible pour les profils qui existent déjà dans la configuration enregistrée et n'ont aucune
modification non enregistrée ; enregistrez d'abord un profil nouveau ou modifié.

Lorsqu'un seul profil existe, `--profile` peut être omis. Avec plusieurs
profils, il est obligatoire. Mjolnir définit la variable du répertoire personnel choisi et l'environnement
du profil, installe exactement le harness épinglé dans son propre cache, et démarre
ce harness en tant qu'agent ACP. Il lit les méthodes qu'annonce le pont :

| Harness | Ce que fait `mj login` |
| --- | --- |
| Codex | `authenticate` ACP pour `chat-gpt` (navigateur) ou `api-key` (clé d'environnement) |
| Claude Code | Aucune méthode ACP ; exécute `auth login` via la CLI Claude installée dans le harness épinglé de Mjolnir |
| Kimi Code | Exécute la méthode ACP qu'il annonce ; ne se replie sur `kimi login` que lorsque le pont ne peut pas s'exécuter |
| Grok Build | Exécute `grok login` pour sa méthode `grok.com` ; se replie sur la CLI lorsque le pont ne peut pas s'exécuter |
| Muse Code | Exécute la méthode ACP `terminal` `muse-acp login` |
| OpenCode | Exécute l'`opencode auth login --standalone` épinglé |
| DSH | rien ; `mj login` refuse le profil, qui s'authentifie avec `DEEPSEEK_API_KEY` |
| MiniMax Code | rien ; `mj login` refuse le profil, qui s'authentifie avec `MINIMAX_API_KEY` |

Utilisez `--method <id>` lorsqu'un pont annonce plusieurs méthodes. Utilisez `--cli` pour
contourner ACP et exécuter la commande du harness trouvée dans `PATH`, ce qui est le comportement des
versions antérieures. Un pont qui n'annonce aucune méthode utilisable se replie sur la
CLI de la même installation épinglée. Un échec au sein d'une méthode ACP choisie est
signalé au lieu de tenter discrètement un autre parcours.

Pour les harness dotés d'une connexion ACP, se connecter installe ou réutilise le harness
épinglé : le contrôleur n'a donc pas besoin d'une installation séparée de ce
harness. Claude agent-acp n'annonce aucune méthode de connexion : Mjolnir exécute donc
`auth login` via la CLI Claude de l'installation épinglée. Un profil
qui pointe vers votre propre répertoire personnel OpenCode ou Muse se connecte plutôt via la CLI de ce harness
installé : Mjolnir n'exécute jamais le binaire épinglé sur une base de données de connexion
qu'il ne détient pas. Un profil doté de son propre répertoire personnel géré par Mjolnir obtient le
parcours épinglé. Les profils à clé d'API, et les profils dont le harness est configuré pour une
clé d'API plutôt que pour une connexion native, n'ont pas de connexion interactive.

Sous macOS, Claude Code conserve sa connexion dans un seul élément du trousseau plutôt que dans le
répertoire personnel ([anthropics/claude-code#20553](https://github.com/anthropics/claude-code/issues/20553)) :
`mj login` pour un profil Claude y laisse donc `CLAUDE_CONFIG_DIR` non défini et
se connecte à cet unique élément. Tous les profils Claude d'un Mac le partagent.
Mjolnir copie la connexion actuelle dans le répertoire personnel préparé d'une session lorsque la session
s'exécute dans un conteneur ou sur une autre machine, où le trousseau n'est pas disponible.
Le trousseau fait foi à chaque lancement. Un setup-token enregistré a
la priorité. Pour une session en conteneur de longue durée, préférez le setup-token, car
l'autorisation OAuth copiée peut tourner alors que les deux copies détiennent encore le même jeton
d'actualisation.

Après la connexion, Mjolnir compare le marqueur d'authentification avant et après la
commande et indique s'il a changé. Une mise à jour réussie est réconciliée dans les
sessions actives tant que le démon s'exécute.

### Setup-token Claude à longue durée de vie

L'autorisation OAuth normale de Claude tourne. Un contrôleur et une session copiée peuvent se disputer
le même jeton d'actualisation lorsqu'il expire. Pour les sessions gérées de longue durée,
créez un setup-token qui ne tourne pas :

```console
mj login --profile claude-work --setup-token
```

Cela exécute `setup-token` via la CLI Claude de l'installation épinglée de Mjolnir,
le vérifie avec `auth status` et le stocke sous le répertoire de configuration de Mjolnir,
dans :

```text
profiles/<profile-id>/claude-oauth-token
```

Les sessions nouvelles et reprises le reçoivent sous la forme de `CLAUDE_CODE_OAUTH_TOKEN`. Il couvre
les requêtes aux modèles, pas Claude Remote Control ni les connecteurs claude.ai. Supprimez ce
fichier pour ramener le profil à ses identifiants synchronisés normaux. `--setup-token` n'est
valide que pour les profils Claude ; il est incompatible avec `--method` et `--cli`.

## Ce que contient le répertoire personnel préparé d'une session

Chaque session s'exécute depuis un répertoire personnel préparé qui n'appartient qu'à elle. Sur un environnement
d'exécution bare sur cette machine, c'est `workers/<session id>/profile` sous le répertoire de données
de Mjolnir (`profiles/<session id>/muse` pour Muse), dans un conteneur
`/var/lib/hel/profiles/<session id>`, et sur une machine SSH ou une instance EC2
`~/.local/share/hel/profiles/<session id>`. La variable du répertoire personnel du harness, comme
`CODEX_HOME` ou `CLAUDE_CONFIG_DIR`, pointe vers lui, sous macOS comme ailleurs.
Fermer la session le supprime.

Mjolnir ne copie pas un répertoire personnel entier. Il ne copie que cette liste d'autorisation
depuis le répertoire personnel du profil :

| Harness | Entrées du répertoire personnel préparé |
| --- | --- |
| Codex | `auth.json`, `config.toml`, `AGENTS.md`, `instructions.md`, `rules/`, `skills/` |
| Claude Code | `.claude.json`, `.credentials.json`, `settings.json`, `CLAUDE.md`, `skills/`, `plugins/` |
| Kimi Code | `credentials/`, `config.toml`, `device_id`, `AGENTS.md`, `SYSTEM.md`, `mcp.json`, `skills/`, `agents/`, `plugins/` |
| Grok Build | `auth.json`, `config.toml`, `AGENTS.md`, `agent_id`, `skills/`, `plugins/` |
| Muse Code | `auth.json`, `settings.json`, `trust.json`, `AGENTS.md`, `skills/`, `rules/` |
| OpenCode | `opencode.json`, `opencode.jsonc`, `AGENTS.md`, `skills/`, et les connexions tirées d'`opencode.db`, sous la forme de `.data/opencode/mjolnir-credentials.json` |
| Antigravity | `antigravity-cli/antigravity-oauth-token`, `AGENTS.md`, `skills/` |
| DSH | `AGENTS.md`, `skills/` (préparé, mais DSH ne lit pas les skills) |
| MiniMax Code | `AGENTS.md`, `skills/` et un `config.yaml` généré qui lit `MINIMAX_API_KEY` |

La préparation suit les liens symboliques : un fichier ou un répertoire lié est copié avec le
contenu de sa cible, même lorsque la cible se trouve hors du répertoire personnel du harness. Un lien
dont la cible est absente est ignoré avec un avertissement, et un lien qui ramène dans un
répertoire déjà en cours de copie est ignoré : une boucle n'est donc copiée qu'une fois.

Les répertoires `skills/synced/` et `skills/.trash/` propres à Claude Code, et le
`skills/.system/` propre à Codex, ne sont pas copiés ; consultez
[Synchronisation des skills](#synchronisation-des-skills).

Mjolnir ajoute ensuite ses propres fichiers au répertoire personnel préparé :

- sur localhost, le skill géré `mj` (consultez [Skills gérés](#skills-gérés)) ;
- la réplique de la mémoire du projet de la session, sous `projects/` ;
- pour une session Claude avec des sous-agents Mjolnir, ou pour un sous-agent Claude, le
  serveur MCP `mj-agents` dans `.claude.json`, et une règle d'autorisation dans
  `settings.json` pour chacun de ses outils, afin que Claude ne demande jamais rien avant qu'un
  sous-agent ne rende son compte rendu ou qu'un parent n'en démarre ou n'en attende un ;
- pour un profil Codex doté d'un [fichier de profil](#fichiers-de-profil-codex), ce fichier
  fusionné dans `config.toml` ;
- pour un profil Codex doté d'un fournisseur personnalisé, le `models.json` généré et
  la ligne de `config.toml` qui pointe vers lui ;
- pour Kimi Code sur une cible autre que cette machine, le serveur MCP d'historique `mj-memory`
  dans `mcp.json` ;
- pour Muse, le profil d'autorisations dans ses paramètres ;
- pour OpenCode sous une politique sans contrainte, le paramètre `"permission": "allow"`
  dans `opencode.json` ;
- pour chaque session OpenCode, des règles d'autorisation dans `OPENCODE_CONFIG_CONTENT`
  qui désactivent l'outil `execute` d'OpenCode, afin que les outils `mj-agents` soient des
  outils ordinaires nommés `mj-agents_spawn` et ainsi de suite au lieu de n'être accessibles que
  par des scripts, et, sauf si la session utilise la délégation propre à OpenCode
  (Natifs), son propre outil `subagent`, règles qui portent aussi l'approbation de GitHub CLI
  et, avec les approbations configurées, désactivent les outils d'OpenCode qui ne
  consultent jamais ses autorisations. OpenCode nomme un outil `<server>_<tool>` : un autre
  serveur peut donc porter le même nom qu'un outil Mjolnir ; le worker n'approuve donc jamais
  lui-même les demandes d'OpenCode pour les outils de Mjolnir, et avec les
  approbations configurées, le
  [gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir) les examine ;
- pour OpenCode avec les approbations configurées, le plugin du gardien de Mjolnir dans
  `OPENCODE_CONFIG_CONTENT`, dont le hook d'autorisation s'exécute après les règles d'OpenCode
  et fait demander une action autorisée qui peut atteindre l'extérieur de l'espace de travail ;
- l'approbation de GitHub CLI dans la configuration propre au harness, avec les approbations
  configurées : `rules/mj-gh.rules` pour Codex, `config.toml` pour Kimi Code et
  Grok Build, les préfixes de commande de muse-acp pour Muse Code, et les autorisations de projet
  d'agy pour Antigravity. Claude Code reçoit `Bash(gh:*)` dans les `allowedTools`
  de chaque requête d'ouverture de session : l'autorisation est donc limitée à la session et aucun
  fichier de paramètres n'est modifié. OpenCode lit ses documents de configuration dans l'ordre
  et retient la dernière règle correspondante : son approbation va donc dans
  `OPENCODE_CONFIG_CONTENT`, le document que Mjolnir fournit en dernier, où une
  règle ultérieure d'un projet ou d'un profil ne peut pas la masquer. Les demandes d'autorisation
  `gh` de DSH reçoivent leur réponse du worker ;
- pour DSH, l'`AGENTS.md` préparé dans le `DSH_ACP_DATA_DIR` de la session (avec
  `DSH_ACP_SYSTEM_PROMPT` vidé), et le `permission_mode` de dsh-acp à chaque
  ouverture de session : `ask` avec les approbations configurées, `allow` sous une
  politique sans contrainte ;
- dans un conteneur ou sur une instance EC2, une note dans le fichier d'instructions
  (`AGENTS.md` ou `CLAUDE.md`) indiquant que l'environnement est jetable.

L'historique, les caches, les clés SSH et GPG, les fichiers de configuration du shell, la configuration cloud, l'état
de l'éditeur et les identifiants des registres de paquets ne sont pas copiés simplement parce qu'ils se trouvent
sous votre répertoire personnel. L'historique natif propre au répertoire personnel du profil n'est pas copié
non plus, et rien de ce que Mjolnir ajoute n'est jamais écrit dans le répertoire personnel du profil. Un répertoire
personnel préparé isole l'état de l'agent ; il ne place pas dans un bac à sable un processus local sans isolation, qui s'exécute
sous votre compte et peut lire tout votre répertoire personnel.

### Sessions des versions antérieures

Les versions antérieures exécutaient une session locale de Codex, Kimi Code ou Grok Build, ainsi qu'une
session Claude Code sous macOS, depuis le répertoire personnel du profil lui-même. Une telle session encore
ouverte continue de s'exécuter depuis cet emplacement jusqu'à ce qu'elle soit suspendue puis reprise, ou
déplacée, ce qui la prépare comme n'importe quelle autre. D'ici là, ses identifiants et ses skills ne sont
pas synchronisés.

Ces sessions laissaient aussi leurs répliques de mémoire du projet sous `projects/hel-*` dans
le répertoire personnel du profil. Mjolnir ne les supprime pas : plusieurs instances de Mjolnir peuvent
partager un répertoire personnel de profil, et une instance ne peut pas distinguer une session arrêtée d'une autre instance
d'une session terminée. La mémoire du projet elle-même est conservée dans le répertoire de données de Mjolnir :
vous pouvez donc supprimer à la main un répertoire `projects/hel-*` restant une fois
sa session fermée. Dans un répertoire de projet Claude Code, conservez les transcriptions
natives de la session.

Les octets des identifiants ne voyagent que dans des messages directs du contrôleur au worker. Ils sont
exclus du journal d'événements durable et des archives de récupération. Des empreintes et des
horodatages de fraîcheur peuvent apparaître dans les journaux ; le contenu des identifiants, jamais.

## Serveurs MCP

Un serveur MCP stdio ajouté avec `mj mcp add` est disponible pour toutes les sessions, et non pour
un seul profil de harness. C'est ainsi qu'une personne ajoute un serveur tiers comme
Context7 ou l'index de code d'une entreprise ; les entrées placées dans un profil de harness n'atteignent que
ce harness, et jamais les sous-agents ni les relecteurs de Mjolnir.

```sh
mj mcp add context7 -- npx -y @upstash/context7-mcp
mj mcp add linear --env-from-secret LINEAR_API_KEY -- npx -y mcp-remote https://mcp.linear.app/mcp
mj mcp list
mj mcp remove context7
```

La même liste se trouve dans les Paramètres, sous **Sessions › Serveurs MCP**, dans le tableau de bord
du terminal et dans la visionneuse web, où un serveur peut être ajouté, modifié ou retiré,
puis enregistré comme n'importe quel autre paramètre. Une valeur saisie à cet endroit dans les variables
d'environnement d'un serveur est stockée en texte littéral, et la visionneuse web n'affiche jamais une
valeur littérale qu'elle détient déjà ; utilisez `mj mcp add --env-from-secret` ou
`--env-from-env` pour stocker plutôt une référence.

La configuration se trouve sous `[mcp.servers.<name>]` dans `config.toml`, avec
`command`, des `args` facultatifs et un `env` facultatif. Les entrées d'environnement acceptent les
mêmes formes littérale, `{ from_env = "NAME" }` et `{ from_secret = "NAME" }` qu'un
profil : les clés ont donc leur place dans `secrets.toml` plutôt que dans le fichier de configuration.
Les noms se limitent aux lettres ASCII, aux chiffres, à `-` et à `_` ; `mj-agents`,
`mj-memory`, `mj-review` et `mj-util` sont réservés aux serveurs de Mjolnir.

Mjolnir transmet un serveur configuré à Codex, DSH, OpenCode, Grok, Muse et
Antigravity via ACP, et l'écrit dans le `.claude.json` ou le `mcp.json` de Kimi
préparés pour ces deux harness. Les sous-agents et les enfants relecteurs le reçoivent
par la même configuration de lancement. Les nouvelles sessions le prennent en compte automatiquement ;
appliquez-le à une session en cours d'exécution avec `mj restart <session>` et à une session arrêtée
avec `mj resume <session>`. La commande doit exister sur la cible de la session : ainsi,
une session en conteneur ou SSH a besoin que le serveur y soit installé.

Un serveur configuré appartient à la personne, et non à Mjolnir : Mjolnir n'ajoute aucune règle
d'approbation pour lui. Claude et les autres harness demandent une autorisation pour ses outils comme ils le feraient pour
un serveur du profil, et Antigravity ne l'autorise pas. Seules les sessions localhost
reçoivent le skill géré `mj` : une session en conteneur ne peut donc pas modifier la
configuration du démon ; faites la modification depuis une session localhost ou sur
l'hôte du démon.

## Historique des sessions natives

Un harness écrit son propre enregistrement d'une session, comme un rollout Codex sous
`sessions/` ou une transcription Claude Code sous `projects/`, dans le répertoire personnel depuis lequel il
s'exécute. Pour une session que Mjolnir exécute, il s'agit du répertoire personnel préparé de la session, et non du répertoire
personnel de votre profil, sur cette machine comme sur toute autre cible. Mjolnir inclut
l'enregistrement natif dans les points de contrôle de la session et le supprime avec la session.

Ce que cela signifie :

- La commande de reprise propre à votre harness, comme `codex resume` ou
  `claude --resume`, ne liste pas les sessions que Mjolnir exécute. Retrouvez-les et reprenez-les
  plutôt via Mjolnir : les onglets **Actives**, **Suspendues** et **Archivées** de la
  boîte de dialogue des sessions (`prefix+g`), `mj resume` ou `mj history sessions`.
- L'onglet **Importation** et `mj import` lisent les répertoires personnels de vos profils : ils ne listent donc que
  les sessions que vous avez exécutées en dehors de Mjolnir.

## Réconciliation des identifiants

Le démon réconcilie chaque profil avec ses sessions actives environ une fois par
minute et peut déclencher un passage immédiat après un échec d'authentification.
Chaque session, y compris une session sur cette machine, a sa propre copie de la connexion dans
son répertoire personnel préparé. Normalement, le répertoire personnel du profil côté contrôleur fait foi et
remplace les copies plus anciennes des sessions. Si une connexion tournante devient plus récente dans une
session, cette copie peut devenir la référence puis se propager aux sessions sœurs.
Plusieurs sessions d'un même profil détiennent donc des copies d'une même autorisation tournante,
tout comme les sessions en conteneur.

Les connexions de Codex, Kimi Code et Muse Code sont actualisées avant leur expiration lorsque
c'est possible. Pour Claude, préférez le setup-token à longue durée de vie décrit ci-dessus. Un
échec de réconciliation est signalé plutôt qu'écarté silencieusement.

L'authentification GitHub est distincte de l'authentification des harness. Mjolnir lit
`GH_TOKEN`, puis `GITHUB_TOKEN`, puis `gh auth token --hostname github.com`. Il
envoie le jeton actif à chaque session active non locale, y compris SSH sans isolation, afin que
Git en HTTPS et `gh` fonctionnent sans copier de clés SSH. Localhost sans isolation est exclu.
Le jeton GitHub est aussi exclu des points de contrôle et des archives.

## Synchronisation des skills

Chaque harness pris en charge, à l'exception de DSH, résout les skills gérés par Mjolnir à partir de
`skills/` sous le répertoire personnel de son profil. Mjolnir considère la copie du contrôleur comme
faisant foi et l'envoie aux sessions actives au même cycle de réconciliation.
Ce sens est délibéré : une session ne peut pas écraser l'arborescence canonique des skills
sur votre machine. DSH peut charger des skills depuis ses propres arborescences `.agents/skills`,
mais Mjolnir ne les gère pas encore.

Claude Code et Codex conservent aussi leurs propres skills sous `skills/`. Claude
Code fournit `skills/synced/` à partir de votre compte claude.ai et déplace les skills qu'il
retire dans `skills/.trash/`. Codex écrit ses skills intégrés dans
`skills/.system/`. Ces répertoires appartiennent au harness, qui les écrit
dans le répertoire personnel depuis lequel il s'exécute, quel qu'il soit, y compris celui d'une session. Mjolnir ne
les prépare pas, ne les compare pas et ne les envoie pas, et il ne les remplace ni ne les supprime jamais dans une
session.

La synchronisation lit le `skills/` côté contrôleur de la même façon que la préparation au lancement le copie.
Elle suit les liens symboliques, omet un lien dont la cible est absente et lit
une seule fois un répertoire qui renvoie vers lui-même : un skill lié fait donc partie à la fois de
l'arborescence préparée et de l'arborescence synchronisée. Elle n'écrit que dans le répertoire personnel préparé de la session,
jamais dans votre propre répertoire `skills/`.

L'arborescence entière voyage sous la forme d'une seule archive compressée avec gzip, encodée en base64, dans une
seule trame de relais de 8 MiB. Les limites de taille s'appliquent aux tailles compressées :

- **1 MiB par fichier, compressé** (`MAX_SKILLS_FILE_BYTES`). Mjolnir mesure un
  fichier en le compressant isolément ; un fichier de 1 MiB ou moins tient toujours. Un
  fichier plus grand qui dépasse encore 1 MiB une fois compressé, ou un fichier qui ne peut pas
  être lu, est exclu de la synchronisation, et le reste de l'arborescence est tout de même synchronisé. Le
  démon et le worker de chaque session journalisent un avertissement la première fois qu'ils ignorent un
  fichier, avec le fichier dans leur champ `path` : `skills file is <size> bytes and
  compresses to <compressed> bytes, above the 1048576 byte limit; leaving it
  out of skills sync`. Les exclusions suivantes ne sont journalisées qu'au niveau debug. La préparation
  au lancement n'a pas de limite de taille de fichier : une nouvelle session démarre donc avec le fichier ; le
  prochain envoi d'une arborescence modifiée le retire de la session.
- **4 MiB par arborescence, compressée** (`MAX_SKILLS_ARCHIVE_BYTES`), en comptant le contenu
  des fichiers, les chemins et quelques octets par fichier. Le base64 transforme 4 MiB en environ 5,3 MiB,
  ce qui laisse de la place dans la trame pour le reste du message.
- **64 MiB par arborescence, non compressée** (`MAX_SKILLS_TREE_BYTES`). Cette limite
  empêche une petite archive de se décompresser en occupant plus de mémoire qu'un worker ne devrait
  en utiliser. De vrais skills atteignent la limite compressée bien avant celle-ci. Un fichier
  plus grand que cette limite est exclu sans être lu.
- **1 024 fichiers par arborescence** (`MAX_SKILLS_FILES`).

En pratique, le texte se compresse bien : des skills comportant plusieurs mégaoctets de
Markdown, de HTML ou de scripts tiennent donc. Par exemple, une page de démonstration HTML de 2,2 MB se compresse
en environ 300 KB. Un binaire versionné, comme une image, une archive ou un fichier de
modèle, ne se compresse presque pas : un tel fichier de plus de 1 MiB reste donc exclu.

Les répertoires qu'un harness conserve pour lui-même ne comptent pas dans ces limites. Une
arborescence qui dépasse l'une des limites de taille par arborescence, ou qui compte plus de 1 024 fichiers, n'est pas
élaguée : la réconciliation échoue pour toutes les sessions de ce profil, synchronisation des identifiants
comprise, jusqu'à ce que l'arborescence revienne dans les limites.

Une session dont le worker provient d'une version antérieure aux archives compressées (protocole de relais
23) ne lit que le format non compressé. Jusqu'au remplacement de ce worker,
au prochain moment de repos de la session après la mise à niveau, Mjolnir lui envoie l'arborescence
non compressée, avec des limites qui portent sur les tailles brutes : 1 MiB par fichier et 4 MiB par
arborescence. Un fichier de plus de 1 MiB est exclu de cette session, et l'avertissement du démon
indique qu'il est `above the 1048576 byte limit of an uncompressed skills archive`.

### Skills gérés

Mjolnir installe le skill `mj` dans les sessions localhost. Vous pouvez demander au modèle
de « configurer mj avec ... » ; le skill explique comment modifier votre configuration de Mjolnir
et inclut la [référence de configuration](/fr/configuration/).
Il enseigne aussi l'orchestration des sessions via la CLI `mj`. Les agents localhost
reçoivent les chemins de configuration et de données du démon propriétaire, afin que leurs commandes
s'adressent à la même instance de Mjolnir.

Les sessions en conteneur, SSH et EC2 ne reçoivent pas ce skill de CLI de l'hôte. Leurs
outils MCP de délégation et d'historique des sessions portent leurs propres instructions. La préparation
au lancement et la réconciliation continue des skills appliquent toutes deux cette distinction,
y compris en retirant une copie plus ancienne d'une session isolée. Le répertoire `skills/mj/`
est réservé : les sessions localhost reçoivent la copie gérée et les sessions
isolées l'omettent, même si le profil contient une copie de l'utilisateur. Votre propre répertoire
`skills/` n'est pas modifié.

Le rappel des sessions est fourni par le serveur MCP `mj-memory` :
`list_sessions`, `search_history`, `read_session`, `list_actions` et `summarize_actions`. Ils interrogent l'index des sessions du contrôleur
sur les cibles locales, en conteneur et SSH, sans installer `sw` ni
copier l'index sur la cible. `read_session` renvoie le titre de la session, l'outil,
le projet, les heures de début et de fin et le nombre de messages avec chaque page. Il lit
à rebours avec `tail`, filtre `role="dialogue"` (les tours de l'utilisateur et de l'assistant
sans résumés d'outils ; `search_history` l'accepte aussi), survole les longues
transcriptions avec `max_message_chars` et accepte `"self"` pour la session
appelante. Le `"self"` d'un sous-agent désigne sa session parente et son répertoire de rapport,
car les transcriptions des sous-agents ne sont pas indexées. Claude reçoit ces outils d'historique et conserve
ses notes de projet natives. Les autres harness lisent et écrivent la réplique de mémoire du projet de leur session
avec leurs propres outils de fichiers. Les outils d'historique applicables sont
enregistrés de nouveau lorsqu'une session reprend.

Les lectures d'historique sont bornées et incluent des informations de continuation. L'index peut
être en retard sur les sessions actives, et les transcriptions plus anciennes peuvent manquer d'horodatages ou de sortie d'outils.
Les requêtes nécessitent un contrôleur connecté et expirent au bout de 60 secondes. Les fichiers locaux
de mémoire du projet restent utilisables pendant qu'une requête d'historique attend. Les outils d'historique
ne reprennent ni ne restaurent jamais d'anciennes sessions.
Les skills `recall` et `provenance` fournis par l'utilisateur sont préservés.

L'arborescence de destination est remplacée de façon atomique. Supprimer le répertoire `skills/`
côté contrôleur supprime donc l'arborescence synchronisée à la prochaine réconciliation
réussie. Les autres répertoires de la liste d'autorisation, comme les plugins de harness, sont
préparés à la création d'une session, mais ne font pas partie de cette synchronisation continue
des skills.

## Environnements d'exécution des harness

Mjolnir communique avec les harness via l'Agent Client Protocol (ACP). L'image
d'agent publiée contient déjà la pile de ponts prise en charge. Les cibles en conteneur
utilisent cet environnement d'exécution fourni par la cible.

Les workers bare locaux, SSH sans isolation et EC2 installent au contraire les versions exactes épinglées par la
version de Mjolnir dans `$XDG_CACHE_HOME/mjolnir/harnesses`, ou
`$HOME/.cache/mjolnir/harnesses` lorsque `XDG_CACHE_HOME` n'est pas défini. Ils ne lancent
que le chemin absolu qui en résulte — jamais un exécutable compatible quelconque trouvé dans
`PATH`. DSH fait exception et n'est jamais installé ; voir ci-dessous.

Pour Codex, Claude et Muse, Mjolnir utilise Node.js 22 ou une version plus récente avec npm et npx
lorsque le `PATH` de la session fournit déjà cette pile. Le repli npx de DSH nécessite
Node.js 24.9 ou une version plus récente. Sinon, Mjolnir télécharge la distribution Node.js 24.24.0 épinglée
avec son client HTTPS interne, vérifie sa somme de contrôle SHA-256
publiée et l'installe sous `$XDG_CACHE_HOME/mjolnir/node` (ou
`$HOME/.cache/mjolnir/node`). Le répertoire `bin` géré est placé en tête de PATH pour le
harness et ses processus enfants. Une cible qui dispose d'un miroir de la distribution Node.js
peut définir `NODEJS_ORG_MIRROR` (ou le compatible `NVM_NODEJS_ORG_MIRROR`) sur une URL de base
HTTPS ; Mjolnir vérifie toujours l'empreinte épinglée.

Kimi Code et Grok Build s'installent à partir de leurs artefacts de version directs propres à chaque plateforme,
avec des sommes de contrôle SHA-256 épinglées. Mjolnir lance l'adaptateur `muse-acp`
épinglé via npx et télécharge le binaire Muse natif épinglé,
en vérifiant sa somme de contrôle SHA-256. Linux et macOS, en x86-64 et ARM64, sont
pris en charge. Le binaire Muse natif reste soumis à ses propres conditions en amont.
OpenCode télécharge depuis npm le paquet OpenCode 2 épinglé pour la plateforme
(`@opencode/cli-<platform>`), le même paquet que récupère le programme d'installation propre à OpenCode,
et le vérifie dans le processus. Linux et macOS, en x86-64 et ARM64, sont pris en charge.
L'installation épinglée désactive la mise à jour automatique d'OpenCode afin qu'une session en cours d'exécution
ne remplace jamais son propre binaire.
Mjolnir gère `@brokkai/dsh-acp@0.8.4` dans son cache de harness et l'intègre aux
images de session. Un `dsh-acp` compatible déjà présent dans le `PATH` de la cible peut être
réutilisé ; sinon, Mjolnir installe le paquet épinglé. Il nécessite Node.js 24.9 ou une
version plus récente. Mjolnir réutilise un Node.js système compatible ou fournit son Node.js géré
24.24.0 si nécessaire. Le paquet npm contient le pont natif et l'environnement d'exécution DSH
épinglé. Linux et macOS, en x86-64 et ARM64, sont pris en charge. Linux nécessite glibc
2.34 ou une version plus récente : les distributions musl comme Alpine ne peuvent donc pas l'exécuter.
Mjolnir signale un prérequis manquant et laisse le worker existant intact ; il
n'invoque ni sudo ni un gestionnaire de paquets du système.

Les installations sont adressées par leur contenu et partagées entre les sessions d'un même utilisateur
distant. Une installation trouvée en cache ne déclenche que des vérifications locales du manifeste et de l'exécutable. Les mises à niveau
préparent une nouvelle version avant de remplacer un worker au repos. Les anciennes versions restent
réservées par bail pendant toute la durée de vie du processus ACP — y compris des tours occupés qui durent
des heures — et ne sont supprimées par le ramasse-miettes qu'après la sortie du dernier utilisateur. Pour les images de
conteneur personnalisées, consultez [Images personnalisées](/fr/custom-images/).

## Volet Profils

Le tableau de bord demande à chaque profil configuré sa capacité actuelle et actualise
les profils indépendamment les uns des autres, afin qu'un fournisseur lent ne retarde pas les autres. Appuyez sur
`prefix+shift+r` pour actualiser immédiatement Cibles et Profils.

Le titre du volet, `Profiles ▾`, ouvre un petit menu. Cliquez dessus, ou appuyez sur `.`
lorsque le volet a le focus. **Actualiser** lance la même actualisation que
`prefix+shift+r`, et **Paramètres…** ouvre la page Profils d'agent des Paramètres.

| Harness | Source de quota affichée par Mjolnir |
| --- | --- |
| Codex | Les fenêtres d'utilisation du fournisseur et les heures de réinitialisation. Pour un fournisseur personnalisé, les fenêtres propres au fournisseur lorsqu'il les publie. |
| Claude Code | Les fenêtres d'abonnement de cinq heures et hebdomadaires lorsqu'elles sont signalées. |
| Kimi Code | Les fenêtres d'utilisation renvoyées par le service Kimi configuré. |
| Grok Build | L'extension de facturation ACP du harness. |
| Muse Code | Les fenêtres d'utilisation de l'abonnement natif et les heures de réinitialisation, lorsqu'elles sont signalées. Le démon actualise lui-même la connexion Muse : le relevé ne dépend donc pas d'une exécution préalable de Muse. |
| OpenCode | Aucun endpoint de quota publié ; le profil affiche un relevé indisponible. |
| DSH | Aucun endpoint de quota ; DeepSeek facture à l'usage, donc le profil affiche `API`. |
| MiniMax Code | Fenêtres d'utilisation du M Plan, lues avec la `MINIMAX_API_KEY` du profil. |

`mj quota` affiche les mêmes relevés dans le shell (`--refresh` sonde de nouveau ; `--json` pour les scripts). Lorsqu'une session s'arrête parce que son profil est à court de quota, Mjolnir détermine l'heure de réinitialisation et reprend alors la session, sauf si Jev est désactivé ([Sessions](/fr/sessions/)). Vous pouvez aussi déplacer la session vers un autre profil qui dispose encore de quota.

Un profil Codex sur un fournisseur qui ne publie aucun endpoint de quota, et un profil
DSH, affichent `API` au lieu d'une fenêtre, car ils sont facturés à l'usage. Un
relevé indisponible est affiché comme une erreur pour ce profil ; il ne fait pas
disparaître le profil. Le quota est indicatif, et non un planificateur de contrôle d'admission. La création des sessions reste votre décision.

Mjolnir peut utiliser un profil autre que Claude actuellement disponible pour un travail utilitaire
interne comme le compactage de transcription, lorsque c'est approprié. Il ne déplace pas silencieusement
la session de code principale vers un autre profil.

## Adaptateurs Muse

Muse Code peut s'exécuter via l'un ou l'autre adaptateur ACP, ce qui permet de comparer les deux sur
le même compte et la même machine :

```toml
[profiles.muse-bridge]
kind = "muse"
home = "/home/me/.config/muse"

[profiles.muse-native]
kind = "muse-native"
home = "/home/me/.config/muse"
```

Les deux kinds lisent les mêmes `auth.json`, `settings.json`, `trust.json`,
`AGENTS.md`, skills et historique de session `.data/muse` : les mêmes fichiers de session
natifs sont donc disponibles pour l'un ou l'autre profil. La détection automatique n'ajoute que
le profil `muse`, car les deux kinds exécutent le même exécutable `muse`. Ajoutez un
profil `muse-native` explicitement.

Une session `muse-native` démarre `muse acp --trust-workspace` : l'`AGENTS.md` et les règles
du projet sont donc chargés. Mjolnir écrit ses propres instructions de session dans
l'`AGENTS.md` du répertoire personnel préparé, que Muse lit comme des règles de l'utilisateur. Sur une cible qui
conserve les approbations configurées, la session utilise le mode et le juge d'approbation
propres à Muse. Sur une cible isolée, Mjolnir choisit le mode `allowAll` et démarre
l'hôte avec `--disable-sandbox` : il ne reste donc ni approbation ni bac à sable ; cet
adaptateur accepte des racines d'espace de travail supplémentaires via ACP.

## Limites des harness

Muse prend en charge le chat et les outils en flux continu, les images, les sélecteurs de modèle et d'effort,
les questions d'approbation, l'annulation et la reprise native. `/plan` et `/implement`
basculent le mode Plan de muse-acp, qui déplace la session vers un hôte Muse qui ne peut ni
écrire de fichiers ni exécuter de commandes shell ; l'approbation du plan arrive sous forme de texte de chat plutôt
que sous forme de boîte de dialogue de choix.

Muse détermine le profil d'autorisations d'une session à partir de son fichier de paramètres :
Mjolnir l'écrit donc dans les paramètres Muse préparés. Avec les approbations du gardien, il
prépare `:ask-me`, laisse le bac à sable de Muse activé (en retirant `--disable-sandbox` des
`MUSE_SERVE_ARGS` d'un profil), choisit les approbations `promptUnmatched`
et active l'auto-relecture de muse-acp pour chaque session : un second modèle
Muse en lecture seule relit chaque demande d'approbation avec une politique de sécurité de type Codex,
et une relecture en échec ou inutilisable refuse l'action. Le profil
`:auto-review` propre à Muse n'est jamais préparé, car `muse serve` le refuse.
Les sessions sans contrainte préparent aussi `:ask-me`, mais choisissent les approbations `allowAll`
avec l'auto-relecture désactivée et ne désactivent que le bac à sable
(`--disable-sandbox`) : elles s'exécutent donc sans vérification d'autorisation, comme OpenCode.

L'adaptateur `muse` accepte une seule racine d'espace de travail, sans répertoires attachés.
`muse-native` accepte des racines d'espace de travail supplémentaires via ACP. L'importation native et
la restauration d'un point de contrôle peuvent déplacer l'espace de travail Muse tout en conservant l'identité
de la session. Les archives incluent la session choisie et ses flux enfants, mais pas
les autres sessions ni les identifiants. Les sessions Muse externes proviennent normalement de
`~/.local/share/muse/sessions` (`XDG_DATA_HOME/muse/sessions` lorsqu'il est défini) ; mj
les restaure dans le répertoire de données isolé du profil de destination.

Muse sans contrainte lit et écrit directement les fichiers de mémoire du projet de sa session,
car son bac à sable est désactivé ; avec les approbations du gardien, les écritures
hors de l'espace de travail passent par l'auto-relecture. Il reçoit les outils MCP d'historique des sessions et de relecture de Mjolnir
via muse-acp 0.8.0 ou une version plus récente avec Muse Code 1.3.0 ou une version plus récente. Mjolnir
prépare ces outils à la demande sur les cibles gérées et dans les conteneurs du démon.
Une session dont l'environnement d'exécution Muse n'accepte pas les serveurs MCP, comme une session dans un
conteneur créé à partir d'une image plus ancienne, continue sans ces outils et le
signale ; suspendez-la puis reprenez-la une fois l'image mise à jour. Un relecteur Muse a besoin de ses outils MCP de relecture : il ne démarre donc pas
sans eux. Muse Spark peut aussi fournir l'inférence utilitaire pour les notes de passation
entre harness ; consultez
[Durabilité et récupération](/fr/durability/).

- Kimi Code, OpenCode et DSH n'ont pas de mode d'approbation par gardien qui leur soit propre ;
  sur les cibles sans isolation, le [gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir)
  examine leurs demandes d'outils. Ce n'est pas un bac à sable : préférez donc une
  [cible en conteneur](/fr/containers/) isolée ou EC2 pour un travail non fiable.
- OpenCode communique avec les fournisseurs tiers via sa propre passerelle : il ne
  publie donc aucun endpoint de quota, et son profil affiche le quota comme indisponible. Il
  lit les règles d'autorisation dans `opencode.json` ; avec les approbations configurées, le
  hook du gardien de Mjolnir s'applique aussi. Mjolnir indexe et importe les sessions
  depuis la base de données SQLite d'OpenCode ; une ancienne session JSON ne peut être importée
  qu'après qu'OpenCode l'a migrée vers SQLite. OpenCode ne sert jamais la
  délégation ni l'inférence utilitaire de Mjolnir.
- DSH n'a pas de bac à sable : les commandes s'exécutent directement sur l'hôte, et seuls ses outils
  de fichiers sont confinés aux racines de l'espace de travail. Avec les approbations configurées,
  Mjolnir choisit le `permission_mode` `ask` de dsh-acp à chaque ouverture de session : ainsi,
  chaque écriture, chaque commande et chaque appel d'outil MCP demande une autorisation, à l'exception des appels aux
  outils `mj-agents` et `mj-memory` propres à Mjolnir, que le worker approuve
  sans demander, comme pour les sessions Claude et Codex ; une politique sans contrainte
  choisit `allow`. La bascule Plan fait passer dsh-acp à son mode
  `plan` puis le ramène à son mode `agent`. DSH accepte plusieurs racines d'espace de travail
  et des répertoires attachés. Les points de contrôle conservent le
  `sessions/<id>.json` de la session, et une restauration à un autre chemin d'espace de travail réécrit
  le répertoire de travail de l'enregistrement afin que la session reprenne. Les historiques natifs de DSH
  et les enregistrements de session de dsh-acp peuvent être recherchés, et les enregistrements de dsh-acp peuvent être
  importés. Les enregistrements du stockage de la CLI DSH ne peuvent pas être importés. Une session DSH peut utiliser
  les sous-agents de Mjolnir, et un profil DSH peut les exécuter : il lit la politique de délégation
  dans son `AGENTS.md` préparé et reçoit les outils `mj-agents` via ACP.
  DSH a aussi ses propres sous-agents : Natifs est donc proposé. Mjolnir prépare un
  correctif du répertoire personnel DSH qui omet les plugins de délégation natifs de DSH, sauf si la session
  conserve Natifs, afin qu'un enfant Mjolnir ne puisse pas se prendre pour l'agent racine de DSH.
  Il sert l'inférence utilitaire de la famille DeepSeek
  avec son modèle flash uniquement lorsque son URL de base est celle de DeepSeek,
  `api.deepseek.com`, et que sa clé est définie.
- Un pont personnalisé doit parler la version et les fonctionnalités d'ACP qu'attend Mjolnir.
- Un répertoire personnel de profil est propre à un compte. Ne faites pas pointer deux profils vers le même répertoire personnel
  en attendant qu'ils représentent des comptes différents.
- L'`environment` du profil est stocké en texte clair dans `config.toml` ; ne l'utilisez pas
  comme stockage général de secrets.

Poursuivez avec [Cycle de vie des sessions](/fr/sessions/) pour voir comment interagissent les choix de profil, de modèle, d'effort,
de mode Plan et de reprise.
