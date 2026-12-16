---
title: Relecture de code
description: Configurer les relecteurs et faire relire le travail commité avant le push.
sourceHash: "37148dfb2846"
---

Mjolnir fait relire le travail commité avant le push dès que des relecteurs sont configurés. Un relecteur s'exécute comme une session enfant masquée et utilise le modèle et l'effort choisis pour son emplacement de relecteur. Ouvrez **Relecteurs** sur la bordure inférieure du prompt pour lire sa conversation.

## Configurer les relecteurs

**Paramètres → Relecture de code** sélectionne jusqu'à trois lignes de relecteur. Chaque ligne a un modèle et un effort. **Configurer automatiquement** remplit les lignes à partir des modèles proposés par les profils activés. Au moment de la relecture, Mjolnir choisit un profil activé qui propose le modèle et l'effort de chaque ligne.

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "xhigh"
```

Une liste vide signifie qu'aucun relecteur n'est configuré. Appuyez sur **Configurer automatiquement** dans Paramètres → Relecture de code pour choisir des relecteurs. Il choisit la première combinaison disponible : Terra, Sol et Haiku ; Terra et Sol ; trois Haiku ; deux DeepSeek Flash ; Grok ; ou Kimi K3.1 ou une version plus récente. Il utilise le modèle annoncé le plus récent de chaque famille. Si aucune combinaison n'est disponible, choisissez les relecteurs dans **Paramètres → Relecture de code**. Un choix `--reviewer` au niveau de la session active la relecture, sauf si cette session utilise `--review off`.

Les anciennes clés de configuration `count`, `profile`, `model`, `effort`, `tier`, `trigger` et `enabled` restent lisibles ; `trigger` et `enabled` sont supprimées lors de l'enregistrement des paramètres. Une configuration existante sans `[review]`, ou une table `[review]` sans `reviewers` ni `model`, conserve l'ancienne sélection Auto. Le démon enregistre les lignes de relecteur une fois la découverte des capacités réussie ; si la découverte échoue, il réessaie. Les autres enregistrements de paramètres conservent cette sélection en attente. Une configuration neuve commence sans relecteur. Un `reviewers = []` explicite reste vide.

### Note de relations

Un rédacteur de note est une étape supplémentaire facultative avant le démarrage des relecteurs. Il est désactivé, sauf si vous l'activez dans `config.toml` :

```toml
[review]
brief_writer = { enabled = true, model = "gpt-6.1-sol", effort = "high" }
```

Lorsque le rédacteur est activé, une session de rédaction masquée lit la modification et le reste du dépôt, puis rend une courte liste de relations entre le code modifié et son environnement : qui l'appelle, quoi d'autre lit ou écrit le même état, et quels autres chemins l'atteignent. Chaque élément porte des ancres `file:line`. Le prompt de chaque relecteur inclut ensuite la liste sous « Relations computed from the repository », présentée comme des relations et non comme des constats. `model` est obligatoire tant que le rédacteur est activé, et il est résolu vers un profil activé comme un modèle de relecteur.

Le rédacteur ne bloque jamais une relecture. S'il ne peut pas démarrer, s'il se termine sans rendre son compte rendu, ou s'il est annulé avec la relecture, les relecteurs démarrent sans note et le demandeur voit un avis qui le signale. L'utilisation du rédacteur est imputée à la session demandeuse comme celle d'un relecteur, et la session est fermée lorsque le rédacteur a terminé. Le choix `--reviewer` propre à une session ne change pas le rédacteur.

Le rédacteur est désactivé par défaut, car son effet dépend de la base de code. Sur les propres bogues de Mjolnir dont la cause se trouve hors du code modifié, un rédacteur GPT-6.1 Sol/high a fait passer le taux de détection de relecteurs GPT-6.1 Terra/high d'environ 20 % à environ 56 %. Sur une autre grande base de code Rust, il a fait baisser ce taux, de 17,6 % à 7,8 %, car ses notes manquaient généralement la relation qui comptait. Sur les modifications ordinaires de cette base, il n'a pas réduit les constats confirmés par les relecteurs. Une note rédigée par Terra apportait une part bien moindre de ce gain qu'une note rédigée par Sol : utilisez donc un modèle de la classe Sol pour le rédacteur. Une note Sol/high coûte environ $0,20 aux tarifs de l'API et ajoute le temps d'exécution du rédacteur avant le démarrage des relecteurs. Les mesures se trouvent dans les notes d'évaluation de la relecture du dépôt.

### Paramètres par session

`mj new` et `mj import <harness>` acceptent `--review off|push` et l'option répétable `--reviewer MODEL[:EFFORT]` (jusqu'à trois fois). `--review off` désactive la relecture pour cette session. `--review push` l'active. `--review turn` est refusé. Un choix de relecteurs au niveau de la session remplace la liste globale des relecteurs. Dans l'API, `review.mode` accepte `off` ou `push` ; `turn` est refusé.

La relecture exige une copie de travail Git commitée. Les modifications suivies doivent être commitées avant la relecture ; les fichiers non suivis sont ignorés.

## Points d’étape sur la conception

Mjolnir suspend les relectures d’un arbre de travail après trois relectures complètes consécutives avec constats, puis toutes les deux relectures de ce type après chaque point d’étape (cycles 3, 5, 7… pour une nouvelle série). Les relectures incomplètes ou en échec ne comptent pas. L'agent gèle les modifications, examine les constats récurrents et propose une carte de décision de point d'étape de relecture avec des options concrètes, leurs compromis, des éléments probants et une recommandation. Il peut poursuivre le travail indépendant pendant que vous décidez. Votre réponse déverrouille cette racine et ce cycle, et parvient à l'agent par la boîte aux lettres durable. Si les options changent, l'agent peut retirer la carte et en proposer une autre ; le verrou reste en pause. Les sessions de premier niveau se déverrouillent par la carte de point d'étape. Les sous-agents dotés de `handback` font le point avec leur parent ; les autres sous-agents attendent une réponse directe de l'utilisateur.

Lors d’un point d’étape, **Demander (maintenir la pause)** envoie votre réponse rapide sous forme de question et garde la carte ouverte. L’agent peut y ajouter sa réponse. Dans le terminal, Alt+k pose la question même si une option est sélectionnée. **Guider et reprendre** envoie une instruction et débloque la relecture. Entrée confirme l’option sélectionnée dans le terminal ou, sans sélection, envoie la réponse et relance la relecture.

## Demander une relecture

Les sessions Claude Code, Codex, DSH, Kimi Code et Antigravity reçoivent l'outil `request_review` du serveur MCP distinct `mj-review`. Lorsque la relecture est activée pour une session principale, ces harness reçoivent aussi le verrou de push. L'agent commite son travail et appelle l'outil avant de faire un push. Sans argument, il fait relire le dépôt qui contient le répertoire de travail de la session. `request_review(paths)` fait relire ensemble les arbres de travail nommés en une seule relecture, par exemple pour une modification qui s'étend sur deux dépôts. Une session peut avoir plusieurs relectures ouvertes à la fois lorsqu'elles couvrent des arbres de travail différents : demander la relecture de l'arbre de travail `c` pendant que l'arbre de travail `a` est en relecture démarre une deuxième relecture, et chacune rend son propre verdict. Une demande qui nomme un arbre de travail déjà couvert par une relecture ouverte est refusée, et le refus indique de demander dès maintenant la relecture des arbres de travail libres ou d'attendre ce verdict. Une session dont le worker est antérieur aux relectures simultanées garde une seule relecture ouverte à la fois. `/review` dans Prompt, `mj review start` et `POST /review` démarrent aussi une relecture avant push du travail commité. Le verdict arrive sous la forme d'un message à l'agent. Si une relecture ne peut pas démarrer, le demandeur en voit la raison. `mj review status` affiche la relecture ouverte et le verdict.

Pour `/review`, `mj review start` et `POST /review`, la relecture utilise toujours la branche par défaut. Sur une branche de fonctionnalité empilée sur une branche publiée du même dépôt distant, `request_review` utilise par défaut `base: "auto"` et fait relire les commits situés au-dessus de ce prérequis. Utilisez `base: "default"` pour faire relire par rapport à la branche par défaut avant de faire directement un push d'une branche empilée vers celle-ci. La détection de la base empilée et les exemptions de fusion avec le dépôt distant pour les branches de fonctionnalité exigent `refs/remotes/<remote>/HEAD` ; s'il est absent, exécutez `git remote set-head <remote> --auto`.

Les relecteurs lisent la modification entière depuis sa base de relecture. Ils ne reçoivent pas les constats précédents pour une passe corrective. Un verdict avec constats indique à l'agent de traiter les constats et de demander à nouveau une relecture.

La relecture part du dernier commit relu sans constat lorsque ce commit figure dans l'historique courant et n'est pas plus ancien que la base de comparaison choisie. Sinon, elle part de cette base, normalement la base de fusion avec la branche par défaut ou le prérequis publié d'une branche empilée. Si l'agent fusionne dans le travail relu des commits plus récents de la branche par défaut ou du prérequis publié, la relecture ne couvre que les résolutions de conflits et les modifications ultérieures.

Une relecture sans constat fait avancer la base de relecture. Elle enregistre l'arbre relu dans `refs/mj/reviewed/<tree>`, ou dans `refs/mj/reviewed-stacked/<remote>/<tree>` pour une relecture empilée. Une relecture empilée permet de faire un push vers une branche de fonctionnalité, mais n'autorise pas un push direct vers la branche par défaut. La référence suit le dépôt à travers les points de contrôle de Mjolnir.

## Dérogations et base de relecture

L'outil `override_review` prend des paires de constats et de raisons pour les constats que l'agent ne corrigera pas. Lorsque plusieurs verdicts sont en attente, `path` nomme un arbre de travail couvert par le verdict ; lorsqu'un seul est en attente, il peut être omis. L'agent doit les enregistrer avant de commiter d'autres corrections. La dérogation permet de faire un push des commits relus exacts, mais ne déplace pas la base de relecture. Mjolnir enregistre les arbres couverts par une dérogation dans `refs/mj/overridden/<tree>`, ou dans `refs/mj/overridden-stacked/<remote>/<tree>` pour une relecture empilée, et indique aux relecteurs suivants de ne pas signaler à nouveau les constats écartés. Une relecture sans constat ou l’intégration dans la branche distante par défaut efface la liste des constats écartés.

Enregistrez tous les constats écartés en un seul appel. Vous pouvez modifier et indexer des fichiers suivis. La dérogation vérifie l’arbre du commit HEAD. Un commit qui modifie cet arbre exige une nouvelle relecture. Les anciens workers peuvent exiger un arbre de travail propre jusqu’à leur mise à jour.

`set_baseline(commit, path?)` déplace la base de relecture jusqu'à un commit dont l'arbre a été relu ou couvert par une dérogation. Les relectures suivantes partent après ce commit. Cette action remet le compteur de cycles à zéro et conserve les constats écartés. Les outils `request_review`, `override_review` et `set_baseline` sont fournis par `mj-review`.

Le hook pre-push accepte les arbres enregistrés sous `refs/mj/reviewed/` ou `refs/mj/overridden/`. Pour les branches de fonctionnalité, il accepte aussi les références empilées correspondantes et un commit déjà publié depuis le même dépôt distant, lorsque le push préserve l'historique de la destination. Il autorise également les simples modifications de documentation sans relecture : les fichiers `.md`, `.markdown`, `.rst`, `.adoc` et `.asciidoc` sous `docs/`, `doc/` ou `.agents/plans/`, y compris dans les répertoires de documentation imbriqués. Les fichiers de ces formats dont le nom commence par les préfixes conventionnels `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG`, `NEWS`, `CONTRIBUTING`, `CODE_OF_CONDUCT` ou `SECURITY` sont aussi admis, de même que les fichiers sans extension `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG` et `NEWS` situés à la racine. Le Markdown situé ailleurs reste soumis au verrou, car des applications peuvent l'intégrer comme prompts ou politiques à l'exécution. Les exécutables, liens symboliques, fichiers binaires, scripts, fichiers de configuration, fichiers de verrouillage et fichiers MDX exigent toujours une relecture. Les fichiers d'instructions d'agent connus comme `AGENTS.md`, `CLAUDE.md`, `GEMINI.md` et `SKILL.md`, les fichiers Markdown de prompts et d'instructions, le Markdown placé directement sous `.agents` (y compris `PLANS.md`) et les fichiers sous `.agents/skills`, `.github`, `.claude`, `.codex`, `.gemini`, `.cursor` et `.opencode` restent soumis à la relecture.

L'exemption pour la documentation compare l'arbre entier envoyé par le push avec le commit précédent de la destination ou avec un ancêtre relu qui inclut l'historique de la destination. Pour une nouvelle branche, un ancêtre publié enregistré localement sur le même dépôt distant peut aussi fournir le point de comparaison lorsque l'URL de fetch correspond à la destination du push. Le hook utilise cet historique local sans nouvelle requête réseau. Un commit de documentation par-dessus du code non relu n'est pas admis. Un nouveau dépôt qui ne contient que de la documentation est aussi admis. Les hooks pre-push existants de l'utilisateur s'exécutent toujours pour les push exemptés, et les exemptions ne marquent pas les arbres comme relus. Une fusion de la branche par défaut n'exige pas de relire les modifications déjà couvertes par la base de relecture précédente.

Le hook autorise aussi le push d'une fusion ordinaire à deux parents entre un travail relu ou passé outre et l'historique amont, lorsque Git peut reproduire tout l'arbre fusionné sans conflit. Le premier parent doit descendre d'un commit enregistré sous une référence relue ou passée outre applicable que le second parent ne contient pas, et il doit rester exactement un tel point après avoir écarté ceux auxquels un autre mène. Le second parent doit être la pointe actuelle de la destination, de l'historique d'une branche publiée sur le même dépôt distant lors d'un push vers une branche de fonctionnalité, ou de l'historique de la branche par défaut du dépôt distant (`refs/remotes/<remote>/HEAD`, `main` ou `master`) provenant d'une URL de fetch qui correspond à l'URL de push. Une mise à jour doit aussi conserver l'historique existant de la destination. Une résolution de conflit, une modification supplémentaire, un changement de mode, une modification non relue entre ce point et la fusion, une fusion octopus ou deux points relus ou passés outre indépendants exigent toujours une relecture. `set_baseline` n'est pas nécessaire avant une fusion sans conflit par-dessus un commit passé outre. Le commit de fusion lui-même n'est pas marqué comme relu ou passé outre : les fusions amont ultérieures partent donc toujours de ce point.

## Suivre une relecture

La conversation parente et son prompt restent disponibles pendant que les relecteurs travaillent. Un court état s'affiche au-dessus du prompt. Ouvrez **Relecteurs** pour examiner les sessions de relecture dans l'espace de travail virtuel ; fermez l'espace de travail ou appuyez sur Escape dans la liste Sessions pour revenir. L'interface web fonctionne de la même façon : **Relecteurs · n**, avec le nombre de relecteurs encore ouverts, s'affiche à côté de **Sous-agents · n** dès qu'une session a un relecteur, et ouvre la même liste filtrée sur les relecteurs. **Sous-agents** ne liste que les autres enfants.

Une relecture sans constat fait avancer automatiquement le périmètre relu. Les constats arrivent sous la forme d'un message à l'agent principal, et une relecture en échec en indique la raison. `mj review status` affiche l'état courant et le verdict. `mj review show` lit une relecture terminée après sa fermeture, y compris le modèle, l'effort, le profil, le compte rendu complet, le verdict et l'utilisation de chaque relecteur. Les sessions de relecture sont détruites lorsque leur rôle prend fin ; la sortie de la relecture n'en dépend pas et reste lisible avec `mj review show --session <id> [--review <id>]` et `GET /sessions/{id}/reviews`.

## Comportement au fil du cycle de vie

Les nouvelles sessions principales admissibles capturent une base de relecture même lorsque la relecture automatique est désactivée. Une session est admissible lorsqu'un profil activé peut servir les choix de relecture. Une session démarrée sans base de relecture doit être reprise ou redémarrée après la configuration d'un relecteur admissible. Les sessions enfants ne capturent pas de base de relecture indépendante.

Suspendre une session pendant qu'une relecture est ouverte conserve son résultat pour référence. Le worker du relecteur ne peut pas continuer après la destruction de la cible. Une relecture ultérieure démarre une nouvelle session enfant de relecture.

Pendant qu'une relecture se prépare ou s'exécute, Mjolnir ne démarre ni copie de récupération ni mise à niveau du worker pour cette session ; une copie déjà en cours au début de la relecture est d'abord terminée. Les copies et mises à niveau différées démarrent dès que la relecture se ferme.

Si Mjolnir redémarre pendant une relecture, les workers des relecteurs continuent de s'exécuter. Le démon de remplacement restaure la cible capturée, les sessions de relecture et les résultats terminés, puis poursuit le groupe. Un résultat répété ne duplique pas les constats et n'approuve pas l'arbre deux fois. Les relectures interrompues avant que leur groupe ait pu être enregistré restent non relues au lieu de faire avancer la couverture.

Le trafic de relecture est imputé au profil de relecteur choisi. Un autre identifiant de profil peut tout de même partager des limites au niveau du compte avec le profil principal. Consultez [la configuration](/fr/configuration/#relecture-automatique-review) pour les détails du schéma.
