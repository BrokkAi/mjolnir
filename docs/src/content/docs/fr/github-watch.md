---
title: GitHub Watch
description: Suivre automatiquement les issues et les pull requests créées ou commentées par les sessions Mjolnir.
sourceHash: "0c347fb4ed2b"
---

GitHub Watch est un service du démon qui abonne automatiquement les sessions de premier niveau et les sessions d'orchestration aux issues et pull requests GitHub qu'elles créent, commentent ou relisent, et qui leur transmet l'activité ultérieure par la boîte aux lettres durable de la session. Lorsqu'un sous-agent exécutant crée, commente ou relit une issue ou une pull request, l'abonnement est rattaché à la session d'orchestration ou de premier niveau qui le détient plutôt qu'au sous-agent exécutant. Les curseurs de dépôt, les abonnements, les curseurs d'analyse des outils et les clés d'événements sont stockés dans SQLite : l'interrogation se poursuit donc après un redémarrage du démon sans repartir de zéro.

GitHub Watch n'utilise ni Jev ni aucun classifieur de pertinence local ou hébergé : il fonctionne donc indépendamment de `[jev] enabled`.

## Configurer GitHub Watch

Les paramètres se trouvent dans `config.toml` sous `[github.watch]` :

```toml
[github.watch]
enabled = true
interval_seconds = 60
api_base = "https://api.github.com"
```

`enabled` vaut `true` par défaut et contrôle directement GitHub Watch. `interval_seconds` vaut 60 secondes par défaut ; le démon impose un intervalle compris entre 10 secondes et une heure. `api_base` vaut par défaut l'URL de l'API REST de GitHub et n'a normalement pas besoin d'être modifié. Les clés retirées `local_inference` et `use_gpu` des configurations antérieures sont toujours acceptées au chargement et supprimées à l'enregistrement.

Le démon analyse les appels d'outil terminés des sessions à la recherche d'actions GitHub de création, de commentaire et de relecture (`gh`, `gh api`, `curl` et les outils GitHub MCP), ainsi que des scripts opaques qui affichent l'URL d'issues et de pull requests nouvellement créées (rapprochées par l'heure de création de l'élément et la fenêtre temporelle de l'appel d'outil), y compris les actions qui visent des dépôts extérieurs à la copie de travail de la session. Les abonnements peuvent suivre plusieurs sessions sur la même issue ou pull request, à partir de l'heure de création pour les créateurs et de l'heure de début de l'outil pour les commentateurs, afin que la discussion antérieure à l'abonnement ne soit pas rejouée. L'activité suivie comprend les commentaires sur les issues et les pull requests, les relectures et leurs commentaires, ainsi que les changements du cycle de vie des pull requests, comme une fusion, une fermeture ou une réouverture. La distribution par la boîte aux lettres est durable : elle réveille les sessions inactives ou distribue à un hook de harness pris en charge pour les sessions occupées, plutôt que d'interrompre un appel d'outil en cours.

À la création d'une session, utilisez `mj new --no-github-events` ou l'option **Sans événements GitHub** pour tenir cette session à l'écart de la distribution des événements GitHub. Ses sous-agents Mjolnir héritent de ce refus. Ce paramètre est distinct des identifiants GitHub : une session qui a refusé ne devient pas une cible de distribution, même si elle a un jeton. Consultez la [référence de la CLI](/fr/cli-reference/) et la [référence de l'API](/fr/api-reference/) pour les options de création.

GitHub Watch résout les identifiants pour le dépôt suivi. Une [GitHub App](/fr/github-app/) configurée émet un jeton d'installation limité au dépôt cible. Sinon, `[github] session_token_path` pointe vers un fichier de PAT sur l'hôte du contrôleur et prend le pas sur les jetons de l'App. Lorsque ni l'un ni l'autre n'est configuré (ou lorsque l'App n'est pas installée sur un dépôt externe), Mjolnir se rabat sur `GH_TOKEN`, `GITHUB_TOKEN` ou `gh auth token` dans l'environnement du contrôleur. Les identifiants GitHub permettent au service de surveillance d'accéder aux dépôts ; ils n'activent ni ne désactivent Watch. Consultez [Configuration de la GitHub App](/fr/github-app/) pour la portée du jeton et la configuration.

## Ce que reçoit l'agent

Lorsqu'une session crée, commente ou relit une issue ou une pull request, l'activité ultérieure sur cet élément est mise en file d'attente pour la session abonnée (et ignorée pour les propres actions de la session, grâce aux identifiants d'événements de commentaire et de relecture enregistrés et aux fenêtres temporelles des tours). L'événement donne à l'agent le dépôt et l'identité de l'élément, la modification ou le commentaire, ainsi que son auteur lorsqu'il est disponible. Mjolnir fournit l'événement comme contexte supplémentaire à un hook post-outil pris en charge, ou réveille une session inactive ; il n'envoie pas de nouveau prompt au milieu d'un appel d'outil. Exécuter `/clear` supprime les abonnements GitHub actifs de cette session.

Si aucun événement n'apparaît, vérifiez que le démon est en cours d'exécution, que `[github.watch].enabled` vaut true et que la session n'a pas été créée avec `--no-github-events`. Vérifiez que le démon peut s'authentifier auprès du dépôt suivi. Après avoir activé un paramètre ou modifié les identifiants, laissez l'interrogation s'exécuter de nouveau. L'intervalle par défaut est d'une minute.

Vous pouvez examiner la conversation de la session et la réponse de l'agent pour voir si l'événement a été utilisé. La boîte aux lettres est durable : un événement peut donc attendre le prochain hook pris en charge plutôt que d'être perdu. L'authentification GitHub et les autorisations sur les dépôts sont traitées dans [Configuration de la GitHub App](/fr/github-app/). Pour un diagnostic général, consultez [Dépannage](/fr/troubleshooting/).

## Confidentialité et flux de données

GitHub Watch interroge l'API GitHub configurée (`api_base`) avec les identifiants GitHub du démon ; lorsqu'une [GitHub App](/fr/github-app/) est configurée, la recherche de l'installation et l'émission des jetons contactent aussi `https://api.github.com`. Aucun texte d'élément GitHub ni aucune conversation de session n'est envoyé à Jev ou à GLiDE. Désactivez `[github.watch].enabled` pour arrêter l'interrogation des événements GitHub. Consultez [Sécurité](/fr/security/) pour le tableau complet des flux de données et [Configuration](/fr/configuration/) pour la référence des paramètres.

Les sessions peuvent appeler l'outil `gh_subscribe` de `mj-util` pour suivre une issue ou une pull request existante. Donnez-lui une URL GitHub, `owner/repo#number`, ou `#number` lorsque la session a un seul dépôt GitHub. Les futurs commentaires, relectures et changements d'état des pull requests arrivent sous la forme de notifications GitHub Watch.

## S'abonner à une recherche

`gh_subscribe` accepte aussi une `query` au lieu d'une `target` : un texte de recherche d'issues GitHub comme `repo:owner/name is:issue label:bug crash`, ou une URL de recherche copiée depuis le navigateur (`https://github.com/owner/repo/issues?q=...` ou `/pulls?q=...`). La session est notifiée une fois pour chaque issue ou pull request créée après son abonnement, la première fois que Mjolnir la voit correspondre. Un élément qui ne correspond pas à son ouverture mais reçoit peu après une étiquette correspondante est signalé à ce moment-là. Avec `follow: true`, chaque élément signalé est aussi suivi pour ses commentaires, comme avec `target`.

L'outil renvoie un identifiant d'abonnement comme `ghq-1` et une lecture en anglais courant de la requête. `gh_subscriptions` liste les abonnements à des requêtes de la session, et `gh_unsubscribe` en annule un. Un abonnement à une requête dure jusqu'à son annulation, jusqu'à ce que la session soit effacée avec `/clear`, ou jusqu'à la suppression de la session.

Limites :

- Une requête couvre l'un des propres dépôts GitHub de la session (ceux de son projet). Une requête qui nomme un autre dépôt est refusée avec la liste des dépôts de la session ; démarrez une session sur ce dépôt pour le suivre. Comme les abonnements à des éléments, un abonnement à une requête n'est pas supprimé lorsque les dépôts de la session changent (suivi dans #1858).
- Une session démarrée avec `--no-github-credentials` ne peut pas s'abonner à des requêtes, car le flux est lu avec les propres identifiants de Mjolnir ; `gh_subscribe(target)` fonctionne toujours pour les éléments publics.
- Les éléments qui existaient au moment de l'abonnement ne sont jamais signalés, même s'ils reçoivent plus tard une étiquette correspondante ou sont modifiés. Seuls les éléments créés après l'abonnement le sont. Les horodatages GitHub ont une précision d'une seconde : une issue ouverte dans la même seconde que l'abonnement peut donc être signalée. Le seuil est fixé lors de l'enregistrement de l'abonnement : le plus tardif entre l'heure actuelle et la position dans le flux du dépôt, de sorte qu'un dépôt que le service de surveillance n'a pas lu depuis un moment ne signale pas des éléments qui existaient déjà.
- La correspondance utilise le flux des issues du dépôt, que le service de surveillance lit déjà avec les identifiants de la session : elle ne coûte donc aucune requête à l'API de recherche et n'émet aucune requête lorsque vous vous abonnez.
- Termes pris en charge : `repo:`, `is:issue`, `is:pr`, `is:open`, `is:closed`, `type:`, `state:`, `author:`, `-author:` (`app/<name>` correspond à l'identifiant de bot `<name>[bot]`), `assignee:`, `-assignee:`, `no:assignee`, `label:` (à répéter pour exiger toutes les étiquettes, ou séparées par des virgules pour n'importe laquelle), `-label:`, `no:label`, `in:title`, `in:body`, ainsi que des mots simples ou des expressions entre guillemets, qui doivent apparaître comme des mots entiers dans le titre ou le corps. Les autres termes de recherche GitHub, `OR`, les parenthèses et la correspondance avec le texte des commentaires sont refusés avec un message qui nomme le terme.
