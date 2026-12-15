---
title: Cycle de vie des sessions
description: Créer, mettre en file d'attente, détacher, sauvegarder par point de contrôle, arrêter, reprendre, importer et récupérer des sessions Mjolnir.
sourceHash: "2140ff9eafd1"
---

Une session Mjolnir est une conversation durable associée à la cible sur laquelle s'exécute son harness de code. Le tableau de bord peut aller et venir : le worker côté cible détient la file d'attente durable des prompts et le journal des événements, tandis que le démon propre à chaque utilisateur détient l'orchestration des connexions, du cycle de vie et des points de contrôle, ainsi qu'une projection locale de cet état.

## Symboles d'état des sessions

Chaque ligne de session du terminal commence par un symbole d'état fixe. Les symboles restent visibles dans les projets repliés, les listes de sessions réduites, les barres latérales étroites et les aperçus des espaces de travail.

| Symbole | État |
| --- | --- |
| `◐` | Au travail, y compris les relectures et les commandes en arrière-plan |
| `!` | En attente de votre saisie ou d'une décision de relecture |
| `✓` | Inactive avec une activité non lue, ou relecture terminée sans constat |
| `○` | Inactive sans activité non lue, y compris un sous-agent en veille (sa ligne indique « En veille ») |
| `·` | Activité pas encore disponible |
| `?` | Déconnectée ou injoignable |
| `×` | En échec ou perdue |
| `↑` | Démarrage |
| `↻` | Reprise |
| `⇄` | Déplacement |
| `▣` | Point de contrôle en cours |
| `↓` | Suspension en cours, ou sous-agent qui s'arrête parce que son parent est en cours de suspension |
| `■` | Suspendue |
| `⊗` | Destruction en cours |

Un échec a priorité sur un worker injoignable, qui a priorité sur une demande de saisie, qui a elle-même priorité sur une activité non lue. Lire une session terminée remplace sa coche par le cercle d'inactivité.

Avec le jeu de symboles ASCII (**Paramètres → Avancé → Symboles**, ou automatiquement sur
un terminal sans UTF-8), les mêmes états s'affichent `*` au travail, `!` en attente, `+`
non lue, `-` inactive, `.` inconnue, `?` injoignable, `x` en échec, `^` démarrage, `~`
reprise, `<>` déplacement, `#` point de contrôle, `v` suspension en cours, `=` suspendue et `X`
destruction en cours.

Pour le réglage et la distribution des notifications, consultez [Notifications](/fr/notifications/).

## Besoin d'attention

Une session a besoin de votre attention lorsqu'elle vous attend au lieu de travailler. Il y a quatre raisons, de la plus urgente à la moins urgente :

1. `×` **En échec** : la session, son dernier arrêt ou déplacement, ou sa relecture a échoué.
2. `?` **Injoignable** : le worker ne peut pas être joint, donc rien de ce qui est affiché sur la session n'est à jour.
3. `!` **Réponse attendue** : l'agent a posé une question, ou une relecture a produit des constats auxquels répondre.
4. `✓` **Non lue** : le tour s'est terminé et personne n'a lu ce qu'il a dit.

Une session au travail, en cours de démarrage, en cours de suspension ou déjà lue n'a besoin d'aucune attention.

Chaque onglet d'espace de travail porte le symbole le plus urgent parmi ses propres sessions et le nombre de sessions signalées, comme dans `Default !2`. Un onglet sans rien de signalé ne porte aucun badge. Un en-tête de projet replié et un volet Sessions réduit portent le même badge.

`prefix+o` ouvre la prochaine session qui a besoin de vous, dans cet ordre, et change d'espace de travail lorsque la suivante se trouve dans un autre onglet. `prefix+a` marque toutes les sessions comme lues, ce qui n'efface que la raison `✓` ; les questions, les échecs et les sessions injoignables restent signalés. Consultez [Sessions qui ont besoin de vous](/fr/terminal-surface/#sessions-qui-vous-attendent).

Une session arrêtée dont l'échec a besoin de vous reste dans Sessions jusqu'à ce que vous la repreniez, fermiez la notification ou la détruisiez. `prefix+o` sélectionne sa ligne. Enter la reprend, et `.` ouvre ses actions, qui comprennent **Fermer la notification** et **Détruire la session**.

## Créer une session

Appuyez sur **Créer**, `n`, `N` ou `prefix+c` n'importe où dans le tableau de bord
du terminal. L'assistant complet détermine quatre choses :

1. Un [profil](/fr/profiles/) choisit Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH ou Antigravity, ainsi que les identifiants à utiliser.
2. Une [cible](/fr/targets/) choisit l'environnement local, en conteneur, SSH ou EC2.
3. Une source de projet fournit le répertoire de travail : un [bundle](/fr/workspaces-bundles/) pour une cible gérée, ou un répertoire existant pour une cible bare. Un répertoire bare local n'a pas besoin d'être une copie de travail Git ; un répertoire bare SSH, si.
4. Un récapitulatif final du lancement, avec des répertoires attachés facultatifs et un dimensionnement du conteneur propre à la session lorsque la cible les prend en charge.

Lorsqu'une seule cible est disponible et qu'elle n'a pas de taille à régler, l'assistant
choisit cette cible et saute l'étape de la cible. Par exemple, sur un hôte sans
Podman ni Docker, `localhost` est la seule cible. Les numéros d'étape comptent alors
trois étapes, et le récapitulatif affiche toujours la cible. Une cible en conteneur ou EC2
conserve son étape même lorsqu'elle est la seule, car c'est là que vous réglez sa taille.

**Créer une copie de travail isolée**, dans le récapitulatif final, détermine si une session Git bare
obtient une copie de travail séparée ou utilise directement le répertoire choisi. Cette option est
cochée par défaut pour les copies de travail principales et décochée pour les arbres de travail liés. Les conteneurs, les VM
et les simples répertoires la laissent désactivée. Les récapitulatifs du terminal et du web
proposent tous deux ce choix. Ouvrir un espace de travail vide ne crée pas de session.

Le provisionnement s'exécute en arrière-plan. La nouvelle ligne apparaît immédiatement dans Sessions, son état change à mesure que chaque étape du lancement se termine, et un échec reste visible avec des diagnostics utiles. `prefix+shift+c` annule un lancement en cours sans bloquer le reste du tableau de bord.

Les choix de CPU, de mémoire et de répertoires attachés propres à chaque session sont conservés dans la base de données d'état de Mjolnir, et non dans `config.toml`. Les paramètres du conteneur utilisent la même allocation que la création, la reprise et le déplacement : des CPU entiers et une mémoire en GiB. L'enregistrement valide la taille ; l'admission sur l'hôte a lieu lorsque le prochain conteneur est créé. D'ici là, un conteneur en cours d'exécution continue d'être compté à la taille qui lui a été appliquée. Les modifications du conteneur faites plus tard depuis la palette de commandes (`prefix+:`) → **Paramètres du conteneur** prennent effet à la prochaine création de ce conteneur.

## Travailler, mettre en file d'attente et annuler

Saisissez du texte dans Prompt et appuyez sur `Enter`. Si le harness est déjà en train de répondre, un autre prompt envoyé rejoint la file d'attente durable de cette session. La file d'attente se poursuit dans l'ordre même après la déconnexion de tous les clients terminal et navigateur.

La zone de prompt comprend aussi :

- `!command` pour exécuter `bash -lc` indépendamment dans l'espace de travail de la session.
- `/config` pour ouvrir une boîte de dialogue de paramètres qui liste les paramètres modifiables par l'utilisateur
  annoncés par le harness actif. La politique d'autorisations de la cible détient les paramètres
  d'autorisation ; utilisez `/plan` et `/implement` pour entrer dans le mode Plan ou en sortir. `/config <key>` ouvre les valeurs de ce paramètre, tandis que
  `/config <key> <value>` en applique une directement. Un changement envoyé pendant un
  tour est mis en file d'attente avec le reste du travail.
- `/model` et `/effort` pour changer les paramètres du harness. Un changement envoyé pendant un tour est mis en file d'attente avec le reste du travail.
- `/fast`, `/plan` et `/implement` lorsque le harness actif expose le mode correspondant.
- `/review` pour une relecture avant push du travail commité ; consultez [Relecture du code](/fr/turn-review/).
- Les commandes slash annoncées par l'agent, qui apparaissent dans la complétion à côté des commandes locales de Mjolnir.

Appuyez sur `Esc` pour annuler le tour actif de l'agent ou la commande shell. Cela n'arrête pas le worker, ne supprime pas les prompts en file d'attente et ne détache pas le client. Un prompt qui attend encore de rejoindre le tour en cours reste en file d'attente et s'exécute ensuite : `Esc` est donc aussi le moyen de cesser d'attendre un long appel d'outil. Utilisez `prefix+shift+c` uniquement pour une opération du cycle de vie comme un lancement, une reprise ou un arrêt.

### Quand un tour passe au repos

Un tour se termine normalement lorsque le harness répond. Si le processus du pont du harness se termine, si sa connexion se ferme ou si le worker redémarre, Mjolnir signale un tour en échec en quelques secondes, avec la raison dans `mj wait` et dans la transcription. Des limites facultatives de blocage et la classification des tours activée par clé peuvent aussi mettre fin au tour suivi par Mjolnir, comme décrit ci-dessous.

Le silence est une autre affaire. Un tour peut ne rien envoyer du tout pendant longtemps tout en étant parfaitement sain, car un build de vingt minutes ne produit aucun trafic de protocole. À moins que le classifieur de tours n'identifie avec certitude une demande de saisie de votre part, Mjolnir signale le silence et vous laisse la décision. Dès qu'un tour en cours est resté au repos pendant une minute, `mj sessions --session <id>` affiche `running, no harness activity for about N minutes`, `mj wait` dit la même chose dans son message d'expiration, et la ligne de la session dans les interfaces du terminal et web affiche une horloge `Quiet` à côté des horloges du tour et de l'étape. Si vous décidez que le tour ne reviendra pas, terminez-le avec `mj interrupt-turn` ou `Esc`.

Il arrive qu'un adaptateur écrive son message final et fasse un commit, puis n'envoie pas la réponse qui clôt le tour. Après un long silence, lorsque plus rien n'est en cours d'exécution et que la dernière réponse ressemble à un compte rendu, le classifieur Jev (voir ci-dessous) peut mettre fin au tour suivi. La connexion au harness reste ouverte : une réponse tardive peut donc encore apparaître dans la transcription. L'option `MJ_TURN_STALL_TIMEOUT_MS` fait échouer un tour avec la raison `harness_inactive` après le silence configuré. Elle est désactivée par défaut, car elle met aussi fin à des tours sains qui sont simplement lents.

Mjolnir demande à **Jev**, un classifieur hébergé, de lire quelques éléments difficiles à connaître à partir du seul harness : si l'agent vous attend, s'il est en train de s'arrêter, s'il a de nouveau posé la même question pendant que vous êtes absent, et si un processus en arrière-plan compte encore. Jev est le classifieur GLiDE de Fastino, joint via un proxy exploité par Brokk, et il ne vous demande aucune clé. Il reçoit le texte récent de la conversation : il peut donc être désactivé. Décochez **Paramètres → Confidentialité → Jev (service hébergé)**, ou définissez `enabled = false` sous `[jev]` dans `config.toml`. Consultez [Ce qui quitte cette machine](/fr/security/#ce-qui-quitte-cette-machine-par-défaut).

Lorsque Jev est sûr qu'un tour en cours vous attend, la session est marquée comme en attente (`mj wait` renvoie `input_required`) même si le harness est peut-être encore en cours d'exécution. Lorsqu'une réponse terminée laisse des tâches en arrière-plan listées, Jev décide si l'agent est inactif ou s'attend à continuer. Une faible confiance, les limites de débit et les requêtes en échec ne changent rien : la session conserve son état ordinaire, et les requêtes en échec sont relancées au bout d'une minute, avec un espacement qui monte jusqu'à cinq.

Jev aide aussi à décider quand une session est au repos, c'est-à-dire quand son worker peut être remplacé par une mise à niveau, faire l'objet d'un point de contrôle ou être déplacé sans rien perdre. Un tour, un appel d'outil, un message en file d'attente ou un objectif actif garde toujours une session occupée. Lorsque la seule chose restante est une commande en arrière-plan, comme un observateur inactif ou un serveur laissé en marche pour plus tard, une réponse sûre « personne n'en a besoin » permet de considérer la session comme au repos, et le processus s'arrête avec le worker. Sans réponse sûre, tout travail en arrière-plan restant garde la session occupée. Vos propres shells ne sont jamais jugés de cette façon.

Chaque requête Jev est aussi enregistrée dans `jev-decisions/` sous le répertoire de données du démon et sous chaque racine de worker (quatre fichiers tournants de 8 MiB par propriétaire), afin que vous puissiez voir ce qui a été envoyé et ce que Mjolnir a fait de la réponse. Ces fichiers contiennent du texte de conversation, et les anciennes entrées expirent par rotation. Lorsque Jev identifie un tour en cours comme attendant une saisie, la transcription affiche : **Classifieur : l'agent semble vous attendre. Le harness est peut-être encore en cours d'exécution.** Lorsqu'il met fin à un tour bloqué, l'avis indique que l'agent semblait terminer son travail et que le harness est peut-être encore en cours d'exécution.

## Fonctionnement des sous-agents Mjolnir

Lorsque la délégation Mjolnir est activée, un parent utilise `spawn_worker` de `mj-agents` pour
démarrer un enfant. Lorsque les deux types de tâche sont configurés, `straightforward` sert au
travail borné au chemin clair et `subtle` au travail qui demande davantage de discernement ;
lorsque seul Simple est configuré, l'outil n'a pas d'argument de type de tâche.
`spawn_worker` renvoie un ID d'enfant et un `report_dir` ; `list_agents` affiche l'état,
y compris les échecs de démarrage. Un enfant termine sa mission par un compte rendu ;
les éléments de preuve plus longs ont leur place dans son répertoire de rapport. Utilisez `fetch` pour lister ou copier
des fichiers et des répertoires depuis la cible d'un enfant, et `close` lorsque l'enfant n'est plus
nécessaire.

`send_message` peut livrer un message à un destinataire occupé au prochain point de passage entre outils sur
les harness compatibles ; sinon, il met un tour en file d'attente. Il réveille les destinataires inactifs et
redémarre les enfants en veille. Codex utilisé avec l'API DeepSeek reçoit les messages après
le tour en cours. Claude Code, Codex, DSH, OpenCode et Antigravity prennent en charge
les outils de délégation de Mjolnir ; les outils disponibles dépendent du rôle et de la
configuration de la session. Consultez [Profils](/fr/profiles/) pour la configuration.

## Actions sur une session

Le bouton **⋯** d'une ligne de session, `.` dans le volet Sessions et `prefix+.`
ouvrent le menu d'actions de la session. Le menu regroupe ses actions sous des séparateurs :

- **Contenu** : **Fichiers modifiés** liste les fichiers que la copie de travail de la session a
  modifiés, avec la branche et son écart par rapport à l'amont.
- **Organiser** : **Renommer…**, **Épingler…** et **Désépingler**.
- **Cycle de vie** : **Paramètres du conteneur** (sessions en conteneur uniquement), **Déplacer…**,
  **Suspendre…** et **Redémarrer**.
- Après un simple séparateur : **Détruire…**.

Un bouton **Copier l'ID de session** se trouve dans le coin supérieur droit du menu.

Le menu omet une action qui ne s'applique pas à la session. Une action
qui s'applique mais ne peut pas encore s'exécuter reste dans le menu, grisée, avec la raison.

**Copier l'ID de session** place l'ID complet de la session dans le presse-papiers, pour des commandes
comme `mj wait --session <id>`. Le pied de page confirme la copie avec les huit premiers
caractères de l'ID.

Un clic droit sur une ligne de session dans le terminal ouvre un petit menu au niveau du pointeur,
pour la session de cette ligne et sans déplacer la sélection :

- **Fermer la notification**, grisé tant que la session n'a rien à fermer.
- **Copier l'ID de session**, la même copie que ci-dessus.
- **Créer une session avec ces paramètres** démarre immédiatement une nouvelle session de premier niveau,
  sans boîte de dialogue, en reprenant le profil, l'environnement d'exécution, l'espace de travail, le projet,
  les répertoires attachés, les choix de délégation et le remplacement du modèle de l'oracle, le paramètre de relecture, les refus de GitHub
  et de la mémoire du projet, et la taille du conteneur de la session. Elle laisse de côté le
  titre, la conversation, le lien vers le parent et tout arbre de travail géré, pour lequel elle
  en demande un nouveau. Un modèle ou un effort choisi dans la session n'est pas
  copié ; c'est le profil qui les fournit. Si le profil ou l'espace de travail ne peut plus
  être utilisé, la nouvelle session en prend un autre et le pied de page le signale. Si
  l'environnement d'exécution ou le projet ne peut plus être utilisé, c'est l'assistant de nouvelle session qui s'ouvre
  à la place.

Un clic droit sur un onglet d'espace de travail ouvre **Effacer les notifications** au niveau du pointeur.
Cela ferme chaque notification qui peut l'être dans cet espace de travail, y compris celles des
sessions de sous-agents ; l'élément est désactivé lorsqu'il n'y a rien à fermer.
Les erreurs et les formulaires n'ont rien à fermer et restent signalés, et la barre
d'avis signale toute fermeture que le démon refuse.

## Se détacher et se reconnecter

`prefix+q` détache le client terminal courant. Les tours actifs, les commandes shell et les prompts en file d'attente continuent de s'exécuter sous le démon.

Exécutez de nouveau `mj` pour vous reconnecter. Mjolnir sélectionne l'espace de travail et ouvre la session dont l'agent s'est exprimé le plus récemment. Vous pouvez aussi vous reconnecter via la [visionneuse web](/fr/web-viewer/) authentifiée.

Pendant que le terminal affiche **Ouverture de la session**, `Esc` annule ce rattachement,
sélectionner une autre session bascule immédiatement, et `prefix+q` quitte toujours.
L'ouverture expire au bout de 15 secondes. Une ouverture en échec ou annulée reste suspendue ;
appuyez sur `Enter` sur la session dans Sessions pour réessayer. Annuler le rattachement laisse
l'agent en cours d'exécution.

Une session dont la cible a échoué n'est jamais ouverte d'elle-même : le choix au démarrage
la saute, et la sélectionner affiche un bandeau **Session en échec** avec l'erreur
enregistrée au lieu d'un rattachement qui ne peut pas aboutir. `Enter` sur cette session demande s'il faut
lire sa transcription ou la récupérer, et **Supprimer la session** la supprime. Un avis du démon
concernant une session d'un autre espace de travail commence par le nom de cet espace de travail,
et **Messages récents** dans la palette conserve le texte complet de chaque
avis, avec retour à la ligne, afin qu'un long échec reste lisible après que le pied de page l'a tronqué.

Les enregistrements de brouillons s'exécutent en arrière-plan. Si le démon ne confirme pas un enregistrement dans
les 15 secondes, Mjolnir signale l'incertitude et autorise la sortie. Un avertissement
d'enregistrement de brouillon non confirmé reste visible après la fermeture du terminal ; reconnectez-vous pour
vérifier l'état enregistré.

Arrêter le démon n'est pas la même chose que se détacher :

```sh
mj daemon stop
```

Le démon s'arrête proprement, mais les workers détachés continuent de s'exécuter. Relancer `mj` reconnecte le contrôleur.

## Points de contrôle

Les sessions en cours publient des points de contrôle à chaud incrémentaux dans le stockage local `session-mirrors/` du démon lors de la connexion du worker, de la fin d'un tour, d'un changement de référence ou de commit Git, d'un avis d'interruption EC2 Spot et d'une suspension explicite. Le travail postérieur au dernier miroir publié peut encore être perdu si la cible disparaît. La suspension enregistre un point de contrôle vérifié avant de libérer l'environnement. Les points de contrôle conservent l'état Git : branches, tags, stashes, commits, modifications indexées et non indexées des fichiers suivis et arbres de travail liés dans la copie. Les fichiers non suivis sont perdus sauf s'ils sont d'abord ajoutés avec `git add`. Les fichiers ignorés par Git ne sont jamais conservés.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contient les fichiers temporaires volumineux, les preuves et les reçus. Il est exclu de Git et des miroirs de points de contrôle du démon. Déplacer vers une autre machine le transfère directement ; Suspendre l'abandonne après confirmation de l'abandon de keep.

Sur les cibles EC2 Spot, `.mj/keep` est synchronisé avec S3 par défaut ; sur les autres cibles EC2, activez-le avec `keep_s3 = true` (le paramètre de la cible EC2 ; Automatique l’active sur Spot) ou `mj ec2 create --keep-s3`. Le bucket par défaut, `mj-keep-<account-id>-<region>`, est créé au besoin avec l'accès public bloqué, le chiffrement AES-256 par défaut, le versionnement désactivé et une règle d'annulation des uploads multipart incomplets après un jour. Remplacez-le avec `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]` ; utilisez `keep_bucket = "off"` ou `--keep-bucket off` pour désactiver la synchronisation, y compris sur Spot.

Le démon présigne des URL de courte durée avec ses identifiants AWS et les envoie par le relay SSH ; aucun rôle IAM d'instance n'est requis. Le worker envoie directement à S3 les fichiers modifiés à la connexion, à la fin d’un tour, lors d’un changement de référence ou de commit Git et lors d’un avis d’interruption Spot, en multipart au-delà de 16 MiB ; le démon termine les uploads multipart et supprime les clés retirées. Après la perte d'un hôte EC2, le remplacement automatique ou `mj resume` sur toute cible télécharge les fichiers enregistrés et vérifie leur SHA-256 avant de démarrer le worker. Si le téléchargement ou la vérification échoue, Reprendre s'arrête avant le démarrage du worker, empêchant un répertoire vide d'écraser S3. La barrière après perte Spot préserve le préfixe ; une suspension ou destruction volontaire, ou un déplacement vers une cible sans configuration keep S3 correspondante, supprime le préfixe de session et les uploads multipart incomplets.

Mjolnir vérifie l'archive octet par octet par rapport au SHA-256 de la cible, puis vérifie son manifeste interne et les empreintes de ses contenus avant de l'utiliser. Les identifiants et les jetons GitHub actifs ne sont pas écrits dans les points de contrôle.

## Suspendre en toute sécurité

Sélectionnez une session active, appuyez sur `prefix+:` et choisissez **Suspendre la session**. Suspendre une session :

1. Gèle l'envoi à une limite sûre.
2. Capture et vérifie une archive de récupération à jour.
3. Arrête ses sous-agents Mjolnir, s'il en a (voir ci-dessous).
4. Termine le groupe de processus propriétaire ou le worker distant.
5. Retire le clone géré, le conteneur ou l'instance de la session uniquement après l'arrêt du worker.
6. Laisse l'enregistrement de la session et l'archive vérifiée disponibles pour la reprise.

Si la création ou la vérification du point de contrôle échoue, la suspension refuse le démontage et
signale l'échec. La session et ses sous-agents continuent de s'exécuter. Relancez la
suspension après avoir résolu le problème. Lorsque le point de contrôle lui-même ne peut pas aboutir (par
exemple parce que la cible ou le dépôt est endommagé), choisissez **Suspendre sans point de contrôle…**
(`mj suspend --without-checkpoint`). La confirmation indique
l'âge du point de contrôle précédent auquel la reprise reviendra — ou avertit lorsqu'aucun
point de contrôle antérieur n'existe, auquel cas la session ne peut pas être reprise. Un arrêt sans
point de contrôle libère l'environnement au mieux et signale comme avertissements toutes les
ressources injoignables.

### Sous-agents en veille

Un sous-agent s'exécute sur la cible de son parent. Dans un conteneur, chaque sous-agent
actif occupe des centaines de processus et de threads sur la limite de processus du conteneur,
même lorsqu'il ne fait qu'attendre. Ainsi, lorsque le tour d'un sous-agent se termine
et que son parent en a été informé, Mjolnir le met en veille :

- Son worker et son harness s'arrêtent : il n'occupe donc aucun processus de harness. La mise en veille
  arrête le harness et les processus qui en dépendent ; un processus que l'agent a démarré
  de façon détachée, par exemple avec `setsid`, ne fait pas partie de cette arborescence et peut continuer
  de s'exécuter. C'est pourquoi, lorsque le tour d'un sous-agent se termine, son worker observe quels
  processus il peut trouver dans l'arborescence de processus du worker ou portant le marqueur de cette
  session, et ce que contient la copie de travail, avant de publier le
  résultat du tour. Les deux sont lus ensemble, et ces constats font partie de
  l'enregistrement du résultat : le rapport que reçoit le parent les liste donc comme une
  observation de Mjolnir, avant le texte propre de l'enfant, et rien ne les attend
  ensuite. Un processus hors de ce périmètre, comme une tâche démarrée avec
  `env -i setsid` dont le shell de lancement s'est terminé, n'est pas vu. L'observation n'a
  pas de limite de temps : le tour suivant du sous-agent démarre après elle. Elle
  ne se termine plus tôt que si le harness s'arrête ou se termine, et le résultat indique alors que les
  constats sont indisponibles et pourquoi. Un tour enregistré par un worker plus ancien n'a pas de
  constats, et le rapport le signale. `list_agents` affiche les mêmes lignes sous
  `facts`.
- Sa conversation, son rapport et les fichiers présents sur sa cible restent. Sa ligne
  affiche le symbole d'inactivité et indique « En veille ». Le message de rapport que reçoit le parent
  et `list_agents` le montrent comme terminé, avec `"parked": true`.
- Mjolnir ne met un sous-agent en veille que lorsque rien n'est en file d'attente pour lui. Un sous-agent
  à qui Mjolnir a rappelé de rendre son compte rendu est mis en veille à la fin du tour
  de rappel.
- Lorsque le parent lui envoie un message avec `send_message`, Mjolnir le redémarre
  sur place, attend que son harness ait chargé sa conversation, puis
  livre l'entrée. Cela peut prendre plusieurs dizaines de secondes. Si le démarrage échoue, le
  sous-agent reste en veille, et le parent est informé de ce qui a échoué afin de pouvoir
  réessayer.
- Si la mise en veille échoue, le sous-agent reste actif et l'échec est journalisé.

Une session peut avoir au plus `max_concurrent` sous-agents actifs (consultez
[Configuration des sous-agents](/fr/configuration/#sous-agents-subagents)). Un
sous-agent compte tant qu'il occupe des processus, qu'il soit inactif ou non ; un sous-agent en veille, arrêté ou
en échec ne compte pas. Un `spawn`, ou un `send_message` qui démarrerait un
sous-agent en veille, est refusé au-delà de la limite. Le refus liste les sous-agents
actifs avec leur état et indique qu'un sous-agent libère sa place lorsqu'il
rend son compte rendu ou est fermé.

Lorsqu'un sous-agent ne peut pas démarrer parce que son conteneur n'a plus d'emplacements de processus,
le parent en est clairement informé, avec les valeurs `pids.current` et
`pids.max` du conteneur lorsque Mjolnir peut les lire, et il lui est demandé de fermer les sous-agents dont il n'a
plus besoin.

Fermer un sous-agent en veille ne le démarre pas : il se termine de la même façon que lorsqu'on ferme
un sous-agent inactif, et `list_agents` le signale ensuite comme `"stopped"`.

### Sous-agents et suspension

Une session qui utilise les sous-agents de Mjolnir récupère le travail de chaque enfant sous la forme du
compte rendu que l'enfant rend. Suspendre la session ne suspend que la session
elle-même :

- Chaque sous-agent actif est arrêté et supprimé, sans copie de récupération qui lui soit
  propre. Sa conversation est d'abord ajoutée à l'index de l'historique, si bien que
  `mj sessions --session <child-id>` la retrouve toujours.
- Pendant qu'un sous-agent s'arrête, sa ligne et sa conversation indiquent « Arrêt en cours ».
- Un sous-agent qui a déjà rendu son compte rendu, ou qui est en veille, est
  arrêté sans avertissement, puisque son compte rendu a déjà atteint la session. Un
  sous-agent en veille n'est pas démarré au préalable.
- Lorsqu'un sous-agent n'a pas encore rendu son compte rendu, Mjolnir le signale : « 2 sous-agents
  n'ont pas rendu la main ; la suspension les arrête ». Le terminal et la visionneuse
  web demandent d'abord une confirmation lorsqu'ils voient un sous-agent encore au
  travail ; le terminal en nomme jusqu'à trois, puis compte les autres
  (« Les sous-agents « Alpha », « Bravo », « Charlie » et 2 de plus n'ont pas rendu
  leur travail »). `mj suspend` affiche l'avertissement lorsque la suspension est acceptée, et
  l'API le renvoie dans sa réponse.
- Les sous-agents ne s'arrêtent qu'après la vérification de la copie de récupération de la session : ainsi,
  une suspension qui échoue avant ce point les laisse en cours d'exécution.
- Un sous-agent qui ne peut pas être arrêté normalement, par exemple parce que sa cible
  est injoignable, est supprimé malgré tout. Il ne fait jamais échouer la suspension
  de la session.

Lorsque la session reprend, une ligne de sa conversation liste les sous-agents
que la suspension a arrêtés, et son agent en est informé à son premier prompt : quels
sous-agents ont été arrêtés, sur quoi chacun travaillait, si chacun avait rendu
son compte rendu, et que le travail absent d'un compte rendu a été perdu. L'agent peut les redémarrer
avec `spawn` s'il a encore besoin de ce travail. L'agent n'est informé qu'une fois ; si la
session est de nouveau suspendue avant son prochain prompt, il n'est pas informé à nouveau. Si une
suspension ou un abandon échoue après avoir arrêté des sous-agents et que la session est
toujours en cours d'exécution, la session en est informée immédiatement de la même façon, sans attendre
de reprise.

**Détruire la session…** est une action irréversible distincte, dans l'interface du terminal comme dans
l'interface web. Elle supprime l'environnement, la copie de travail gérée et l'archive de récupération :
le travail qui n'a pas fait l'objet d'un push ou d'un export est donc perdu. La conversation est archivée,
et non supprimée : `mj sessions --session <id>` liste alors la session comme `archived`,
et `mj resume --history <id>` démarre une nouvelle session à partir de sa conversation (consultez
[Historique des sessions](#historique-des-sessions)).
Les nouveaux clones gérés n'ont pas de branche
dans le dépôt source ; leurs branches ne survivent que dans un dépôt distant publié ou dans
l'archive de récupération. Les anciens arbres de travail liés conservent par défaut leur branche gérée
et proposent de la supprimer.

**Interrompre le tour** laisse l'environnement disponible pour d'autres prompts.
Sur les sessions Codex, interrompre un tour arrête l'agent, mais une commande shell que le
tour exécutait peut continuer de s'exécuter jusqu'à ce qu'elle se termine d'elle-même. Codex ne liste pas
cette commande comme tâche en arrière-plan : `mj stop-task` ne peut donc pas l'arrêter non plus
([openai/codex#42717](https://github.com/openai/codex/issues/42717)).
**Fermer le volet** ne fait que fermer une vue ; cela n'interrompt ni ne suspend une session.

## Reprendre sur une nouvelle cible

`prefix+g` et le bouton **Ouvrir** ouvrent la boîte de dialogue des sessions sur les sessions
en cours d'exécution. Appuyez une fois sur `→` pour l'onglet **Suspendues**, qui liste toutes les sessions
Mjolnir non actives, y compris les enregistrements précédemment archivés par un fournisseur.
Les métadonnées d'archive du fournisseur sont affichées en lecture seule. Appuyer sur Enter sur une ligne ouvre
l'assistant de reprise, qui vous permet de :

- conserver le profil d'origine ou choisir un autre profil de harness ;
- choisir une cible compatible et ajuster ses ressources (lorsqu'une seule cible
  convient à la session et qu'elle n'a pas de taille à régler, l'assistant la choisit et
  saute cette étape) ;
- vérifier ou mettre à jour les origines des dépôts si l'historique Git archivé n'existe plus à la source configurée ;
- conserver la file d'attente des prompts en attente ou l'abandonner avant le lancement.

La reprise provisionne une nouvelle cible et restaure l'archive vérifiée ; elle ne ranime pas sur place un conteneur ou une instance périmés. L'assistant vérifie la compatibilité de la cible avant le provisionnement.

Une session en conteneur reprise s'exécute sur l'image que la cible de destination donnerait aujourd'hui à une nouvelle session de son projet : l'image du projet pour cette plateforme lorsqu'elle est attribuée, sinon l'`image` de la cible, sinon l'image de session par défaut. Elle ne conserve pas l'image avec laquelle elle a été créée, même sur la même cible. Les outils dont un projet a besoin viennent de sa [recette](/fr/project-environments/), qui s'exécute de nouveau sur l'image où atterrit la session ; tout ce qui a été installé à la main dans l'ancien conteneur n'est pas repris.

La reprise avec un autre harness est prise en charge. Lorsque le nouveau profil utilise un autre harness, Mjolnir condense la transcription canonique en une note de passation de taille limitée. L'état du dépôt et la conversation visible survivent, mais les détails d'implémentation privés du harness ne deviennent pas un historique portable.

### Reprendre depuis un script

```text
mj resume --session <id> [--profile <id>] [--target <id>] [--queue start|discard]
mj wait --session <id>
```

`mj resume` exécute la même opération que l'assistant, sans assistant. L'enregistrement
propre à la session fournit le profil et la cible lorsque la commande n'en nomme aucun : fermer une
session après la capture et la poursuivre plus tard peut donc se faire par script :
`mj suspend --session <id>`, puis `mj resume --session <id>` lorsque vous voulez la
récupérer. La commande répond dès que le démon a pris en charge la session ; `mj wait`
bloque pendant l'exécution de la reprise et indique la raison en cas d'échec. Ensuite,
`mj set-config`, `mj prompt` et `mj message` fonctionnent comme pour n'importe quelle session active. La même
opération est `POST /api/v1/sessions/{id}/resume` dans
l'[API HTTP](/fr/api-reference/#reprendre-une-session-suspendue).

Pour tester la récupération native d'une session choisie, utilisez **Redémarrer l'agent** dans
la palette de commandes du terminal, ou suspendez puis reprenez cette session avec les
commandes ci-dessus. Cela arrête son worker et en démarre un nouveau, qui tente de
recharger la session native enregistrée. Pour les sessions en conteneur, **Redémarrer l'agent**
conserve toujours le conteneur actuel et
son système de fichiers, y compris les fichiers de l'espace de travail, les caches et les outils installés à la main.
Des valeurs par défaut d'image, des répertoires attachés ou un dimensionnement modifiés ne transforment jamais Redémarrer en
remplacement du conteneur. Les répertoires attachés et le dimensionnement enregistrés s'appliquent lorsqu'un nouvel environnement est
créé explicitement.

Choisissez **Mettre à niveau le conteneur et redémarrer…** dans le menu de la session ou l'option alternative
de la boîte de dialogue Redémarrer pour choisir une image plus récente. La confirmation affiche les deux images
et explique que les montages de l'espace de travail et du cache sont rattachés, tandis que l'état de la couche
en écriture, comme les paquets installés à la main, peut être perdu. Un point de contrôle ne
préserve pas l'environnement entier. Un worker occupé termine le travail accepté avant le début de la
mise à niveau. Les mises à niveau en attente survivent au remplacement du démon et peuvent être annulées
avant le début du remplacement. Les dispositions de stockage non prises en charge échouent avant l'arrêt du
worker. Consultez [Conteneurs](/fr/containers/) pour la limite de ce qui est préservé.

Redémarrer uniquement le démon Mjolnir laisse
les workers détachés en cours d'exécution et n'exerce pas le rechargement natif. Si Codex ou
Claude signale qu'une session native qui n'a jamais reçu de prompt est absente, Mjolnir avertit
et ouvre une nouvelle session native vide sous le même ID de session Mjolnir. Une
session native dont l'utilisation est enregistrée n'est pas remplacée de cette façon. Pour attribuer les workers
pendant un diagnostic, les workers lancés par les versions actuelles de Mjolnir
portent leur `MJ_INSTANCE` propriétaire dans l'environnement du processus ; les workers lancés
avant l'ajout de ce marqueur l'obtiennent après un redémarrage de session pris en charge.

### Reprendre une session locale dans un conteneur

Une session qui exécute l'agent dans un répertoire de cette machine peut reprendre sur une
cible isolée lorsque ce répertoire est une copie de travail Git complète dotée d'un dépôt distant
en réseau. Choisir une telle cible montre ce que fera le déplacement avant que quoi que ce soit ne soit
arrêté, et vous demande de le confirmer :

- quel dépôt distant est cloné, sur quelle branche la session continue, et où ira
  `git push` ;
- combien de commits ne sont pas encore sur le dépôt distant, car ceux-ci voyagent dans le
  point de contrôle ;
- les modifications indexées et non indexées des fichiers suivis, qui voyagent avec cet état Git ;
- que les fichiers non suivis et les fichiers ignorés par Git ne sont pas conservés ;
- si la copie de travail reste sur cette machine.

Ce qui voyage, c'est l'état Git de la copie de travail : les commits absents de toute branche distante, les modifications
indexées et non indexées des fichiers suivis, et les arbres de travail liés situés dans la
copie de travail. `$MJ_KEEP_DIR` voyage lorsque la session est déplacée vers une autre machine ;
la suspension ne l'enregistre pas. Les fichiers non suivis sont perdus à moins d'avoir d'abord été ajoutés avec `git add`.
Les fichiers ignorés par Git — sortie de build, fichiers `.env`, `node_modules` — ne sont jamais
conservés, et tout ce qui se trouve hors de la copie de travail reste sur place. Les étapes d'installation et les fichiers
situés ailleurs sur l'hôte ne sont pas migrés. Un déplacement sur place conserve l'environnement :
ces fichiers restent donc sur le disque.

La règle de branche suit la copie de travail. Un clone géré arrive sur sa branche choisie
ou sur la branche par défaut. Une session ouverte directement sur votre propre copie de travail arrive sur
la branche sur laquelle se trouvait cette copie de travail, et `git push` dans le conteneur fait un push
de cette branche. Dans le second cas, votre copie de travail reste sur cette machine et cesse
de suivre la session : les modifications faites dans le conteneur ne reviennent pas d'elles-mêmes ;
faites donc un push de la branche ou déplacez la session en sens inverse.

Une copie de travail sans dépôt distant en réseau ne peut pas devenir un espace de travail isolé. Ajoutez-en un
(`git remote add origin <url>`) ou gardez la session sur une cible bare ; le sélecteur
indique ce qu'il en est.

## Déplacer une session active

Utilisez **Déplacer…** depuis le menu d'actions de la session lorsqu'une session active doit continuer
avec un autre profil, une autre cible ou les deux. Le déplacement est une seule opération détenue par le démon : il
prépare et vérifie la destination, n'interrompt le tour actif qu'après votre
confirmation, capture un point de contrôle vérifié et restaure la même session logique
sur la destination. Comme l'assistant de reprise, l'assistant de déplacement saute son étape de
cible lorsqu'une seule cible convient à la session et qu'elle n'a pas de taille à régler.
Le récapitulatif du déplacement reste disponible même lorsque les deux sélecteurs de destination sont
sautés. Ses champs Sous-agents, Modèle et Effort partent de la politique
enregistrée de la session. Changer le profil de destination préserve cette politique ;
seule une modification explicite envoie un remplacement.

Ce qui est reconstruit dépend de ce qui change. Lorsque la cible, les répertoires
attachés et l'allocation de ressources restent tous identiques, le déplacement ne remplace que
le harness, sur place. Choisir une autre cible bare sur la même machine revient
à rester identique : deux cibles bare locales, ou deux cibles bare SSH avec la
même connexion, partagent une racine de worker et un espace de travail ; la session conserve donc son
environnement, ne transfère aucun fichier, n'affiche pas de page **Choisir les fichiers** et se contente
d'enregistrer la nouvelle cible. Sur place, le conteneur ou la racine du worker bare, l'espace de
travail, les fichiers non suivis et les caches de compilation sont conservés. Un changement de profil
compatible conserve aussi le worker installé et les fichiers de la conversation native : il
remplace la configuration et les identifiants du profil, amorce les métadonnées de continuation
du relais et redémarre le harness. Il ne téléverse pas et ne restaure pas l'archive de passation
sur la même cible. Un worker installé plus ancien est mis à niveau lorsque c'est
nécessaire pour lire la nouvelle configuration de lancement. Passer à un harness incompatible ou
récupérer un échange échoué restaure à la place la note de passation vérifiée. La confirmation
l'indique : « Seuls le harness et le profil sont
remplacés ; l'environnement et l'espace de travail sont conservés. » Lorsque la cible change pour une autre machine ou un autre environnement d'exécution,
le déplacement démonte la source et reconstruit l'environnement à partir du point de contrôle,
ce qui ne migre ni un processus en cours d'exécution, ni les paquets installés, ni les couches de conteneur,
ni les fichiers situés hors de l'espace de travail déclaré. Ce point de contrôle ne conserve que l'état Git.
Les fichiers non suivis et ignorés par Git ne sont pas conservés. `$MJ_KEEP_DIR` est copié vers la
destination et ne fait pas partie d'un point de contrôle de suspension. Dans les deux cas, l'ancien processus du harness
s'arrête : la mémoire des processus en cours d'exécution est donc perdue.

Un déplacement qui reconstruit l'environnement arrête les sous-agents de la session de la même
façon qu'une suspension (consultez [Sous-agents et suspension](#sous-agents-et-suspension)), et
la confirmation avertit lorsque l'un d'eux est encore au travail. Un déplacement sur place les laisse
s'exécuter lorsque le harness de destination dispose des outils de sous-agents de Mjolnir. Après
l'échange, une ligne de la conversation liste les sous-agents conservés, et
il est demandé à l'agent de récupérer de nouveau leurs rapports. Si le harness de destination
d'un déplacement sur place ne dispose pas de ces outils, le déplacement est refusé tant qu'un sous-agent
s'exécute. Un worker source antérieur au protocole de relais 32 ne peut pas les conserver : le
déplacement les arrête donc, et la confirmation en avertit.

Un déplacement qui reconstruit l'environnement copie l'espace de travail avec rsync : la
machine qui exécute Mjolnir, la source et la destination ont donc chacune besoin de rsync.
GNU rsync et le rsync fourni avec macOS (y compris openrsync) sont pris en charge.
Le déplacement vérifie les options de transfert requises de chaque côté avant d'interrompre
la session.

Si un échange sur place échoue, ou si le démon redémarre pendant qu'il s'exécute, Mjolnir ne
réessaie pas sur place. Il libère l'environnement et laisse la session suspendue
avec son point de contrôle vérifié, et l'interface propose de réessayer ou de reprendre avec les
paramètres précédents.

Les confirmations de la visionneuse web et du terminal affichent à la fois la source et la destination. Si
le profil change de harness, la destination reçoit la même note de passation de taille limitée,
tirée de la transcription, que celle de la reprise avec un autre harness. Les choix de cible obéissent aux règles
actuelles de compatibilité de la reprise ; les combinaisons hôte/arbre de travail non prises en charge échouent avant
l'interruption de la source.

Les prompts et commandes de configuration en file d'attente sont listés pendant la confirmation.
**Abandonner le travail en file d'attente** est le choix par défaut et laisse la destination inactive.
**Exécuter le travail en file d'attente** restaure les entrées dans leur ordre d'origine uniquement une fois la
destination prête. Un prompt actif interrompu n'est jamais rejoué
automatiquement.

Déplacer une session locale dans un conteneur affiche le même aperçu et les mêmes avertissements
que [la reprise d'une telle session](#reprendre-une-session-locale-dans-un-conteneur) : le dépôt distant
qui est cloné, la branche, les commits sans push, les fichiers non commités qui sont
copiés, et si la copie de travail reste sur place. `mj move` affiche ces lignes
avant sa demande de confirmation, et aussi avec `--yes`.

La visionneuse conserve tels quels le dimensionnement des ressources et les répertoires attachés de l'espace de travail
source. Elle propose une confirmation explicite pour effacer le dimensionnement des ressources
hérité et utiliser les valeurs par défaut de la destination ; utilisez l'assistant de déplacement du terminal
lorsque vous devez modifier les ressources attachées.

Si le lancement de la destination échoue, la session reste suspendue avec son point de contrôle
vérifié, et l'interface propose de réessayer ou de reprendre avec les paramètres précédents. Si
l'admission de la file d'attente échoue après que la destination est prête, la destination active est
conservée afin que les commandes acceptées ne soient pas rejouées sur une autre cible. Fermer le
navigateur ou le terminal n'annule pas un déplacement ; utilisez explicitement la commande
d'annulation de l'opération.

Pour Codex, l'archive inclut le fil principal et les résultats des agents enfants qui apparaissent dans sa transcription canonique, mais pas les déroulés privés des agents enfants. Un agent enfant arrêté ne peut pas recevoir de suite après la reprise.

## Importer une session native d'un harness

Le sélecteur `prefix+g` a aussi une vue Importation pour les sessions créées en dehors de
Mjolnir. L'importation prend en charge les sessions de rollout Codex, Claude Code, Kimi Code, Grok
Build, Muse Code, les sessions SQLite d'OpenCode, les enregistrements dsh-acp de DSH et
les conversations d'Antigravity CLI. Les sessions OpenCode doivent avoir été migrées vers SQLite ;
les enregistrements du stockage de la CLI DSH et les sessions de l'IDE Antigravity ne peuvent pas être importés. Les
importations Muse conservent leurs ID de session natifs et prennent en charge le déplacement de l'espace de travail. Muse
accepte une seule racine d'espace de travail.

La vue Importation et `mj import` lisent le répertoire personnel de chaque profil activé. Une session que Mjolnir exécute écrit son historique natif dans son propre répertoire personnel préparé, sur cette machine comme sur toute autre cible : elle n'apparaît donc jamais dans la vue Importation, et la commande de reprise propre à votre harness, comme `codex resume` ou `claude --resume`, ne la liste pas non plus. Retrouvez-la dans l'onglet **Actives**, **Suspendues** ou **Archivées**. Consultez [Historique des sessions natives](/fr/profiles/#historique-des-sessions-natives).

Pour les scripts, choisissez un UUID natif précis ou la session la plus récente :

```sh
mj import codex --latest --bundle myapp --title "Investigate flaky tests"
mj import claude --session <native-uuid> --bundle myapp
mj import grok --latest --bundle myapp
mj import muse --session <native-uuid> --bundle myapp
```

Les importations depuis le tableau de bord qui reprendront dans un projet Git bare affichent les éventuelles
modifications non commitées et proposent une option : **Créer une copie de travail isolée**. Cochez-la pour
créer un clone géré propre sous `.mj/clones/<session id>` à la première reprise.
Les modifications de la source restent dans la copie de travail d'origine. Décochez-la pour reprendre dans cette
copie de travail d'origine avec ses fichiers actuels. L'importation elle-même laisse la copie de travail
inchangée.

Fermez le harness source avant l'importation. S'il modifie la session pendant l'importation, sélectionnez-la de nouveau après son arrêt. Les versions de stockage natif non prises en charge signalent une erreur au lieu d'importer un historique partiel.

Les répertoires non Git ou temporaires modifiés sont omis. Une importation interactive par la CLI ou le tableau de bord affiche ces répertoires avant de poursuivre. Pour une utilisation non interactive de la CLI, passez `--allow-dirty` lorsque la copie de travail a des modifications non commitées et, le cas échéant, `--allow-omitted-non-git`. Consultez la [référence de la CLI](/fr/cli-reference/#importer-une-session-native) pour toutes les options.

## Historique des sessions

L'Historique des sessions de Mjolnir conserve un index de recherche plein texte des sessions de
Claude Code, Codex et des autres harness. Il utilise le format d'index interopérable
de [SessionWiki](https://github.com/jbellis/sessionwiki), un outil distinct.
L'indexation est toujours active. Le seul paramètre est la durée pendant laquelle une session
suspendue est conservée avant que la copie propre à Mjolnir ne soit supprimée :

```toml
[sessionwiki]
archive_after_days = 30
```

La page Historique des sessions de l'écran Paramètres indique l'espace disque qu'utilisent vos sessions et,
pendant que vous saisissez une valeur pour **Archiver après (jours)**, une estimation de ce que cette
valeur libérerait. L'estimation couvre les points de contrôle et les images jointes, et
elle compte chaque session suspendue ancienne, que l'index l'ait déjà rattrapée
ou non : elle décrit donc la politique plutôt que le prochain passage horaire.

### Ce qui est indexé, et quand

Une session en cours d'exécution est indexée à partir de la transcription que détient le démon, et une session suspendue
à partir de son point de contrôle : une session peut donc être trouvée par recherche avant même d'avoir été
fermée. Le démon indexe à son démarrage, lorsqu'une session atteint l'état suspendu,
une fois par heure, à l'ouverture de l'Historique des sessions et lors de la première saisie de texte
dans le filtre de Sessions. La première construction parcourt le stockage de chaque outil et peut prendre
de nombreuses minutes sur un corpus volumineux. Les recherches restent utilisables pendant la construction et affichent
la progression de la synchronisation ; la requête courante s'exécute de nouveau lorsque le passage qu'elle a demandé se termine.
Dans la boîte de dialogue du terminal, `/` ou un clic place le focus du clavier sur la recherche.
Ce qui est stocké, c'est la conversation : les prompts,
les réponses de l'agent, les titres des appels d'outils, le titre de la session et le
répertoire du projet. Les historiques natifs de Codex, Claude Code, Kimi Code, Grok
Build, Muse Code, OpenCode, DSH et Antigravity sont indexés lorsque Mjolnir peut
lire leurs stockages natifs. Chaque instance de Mjolnir n'indexe que ses
propres sessions, et toutes partagent le nom d'outil `mjolnir` : une seule recherche
couvre donc toutes les instances :

```sh
sessionwiki search "flaky migration test"
sessionwiki list --tool mjolnir
```

La recherche trouve la session ; deux commandes lisent à l'intérieur d'une session, ce qui permet à un agent
d'exploiter un résultat sans charger toute une transcription dans son contexte.
`sessionwiki grep --json "<text>" <id>` affiche une ligne JSON par message
correspondant, chacune avec son index et une fenêtre de texte bornée autour de la correspondance.
`sessionwiki show <id> --jsonl` affiche toute la session sous la forme d'un objet JSON par
message, dans l'ordre, afin que `sed` et `jq` puissent sélectionner et tronquer la partie qui vaut la peine
d'être lue.

### Métadonnées des sessions dans l'index

Mjolnir étiquette chacune de ses propres sessions indexées avec le modèle de cible sur lequel elle s'est
exécutée, le profil de harness qu'elle a utilisé en dernier et le type de harness, sous la forme
`mj-target:<target>`, `mj-profile:<profile>` et `mj-harness:<harness>`. Les
étiquettes sont écrites à chaque synchronisation et remplacées lorsqu'une session est déplacée ou change de
profil, et `sessionwiki list` et `sessionwiki tags` les affichent comme n'importe quelle autre
étiquette. Elles existent parce que la tâche d'archivage détruit l'enregistrement propre à Mjolnir d'une
session : sans elles, plus rien n'indiquerait où une session archivée s'est
exécutée. L'onglet Archivées les lit pour ses colonnes PROFIL et CIBLE, et Restaurer
ouvre sur le même profil et la même cible. Une cible qui a depuis été retirée de
`config.toml` est affichée exactement telle qu'elle a été enregistrée, et Restaurer se replie sur le
premier profil et la première cible.

### Rechercher dans la boîte de dialogue des sessions

Dans l'onglet **Actives**, la zone de recherche fait correspondre immédiatement les sessions en cours d'exécution par nom, ID et
espace de travail, à partir de l'état propre au tableau de bord. Elle recherche aussi dans
l'index en arrière-plan, afin que les autres onglets affichent leur nombre de correspondances avant que vous
ne changiez d'onglet. Dans les trois onglets d'historique, c'est l'index qui fournit les résultats. Lorsque la
zone est vide,
chaque onglet liste ce qu'il liste toujours. Avec une requête, chaque onglet ne liste que les
sessions renvoyées par l'index, dans l'ordre de classement de l'index, et chaque ligne
porte le texte auquel la recherche a correspondu. Cela inclut le texte qui n'apparaît que dans
une transcription, ainsi qu'un titre ou un projet que l'index connaît : une session dont vous ne vous souvenez
que par quelque chose qui y a été dit peut donc être retrouvée.

Ouvrir la boîte de dialogue lance une synchronisation de l'index. Le titre de ses résultats affiche l'outil en cours
d'analyse, puis une barre de progression et des nombres de sessions. Vous pouvez rechercher pendant qu'elle s'exécute ;
la requête courante s'exécute de nouveau à la fin de cette synchronisation, de sorte que les messages récents apparaissent
sans avoir à les saisir de nouveau. Le filtre de Sessions fonctionne de la même façon : son premier texte lance
une synchronisation, avec la progression sous la ligne créer/ouvrir/filtrer. Effacer le filtre
met fin à cet épisode de recherche. Une synchronisation en échec ou une connexion interrompue affiche son erreur
au même endroit. Rouvrez l'Historique des sessions, ou effacez puis saisissez de nouveau le filtre, pour réessayer.

Seul un index écrit par un SessionWiki plus récent ferme la zone de recherche de l'Historique des sessions
(consultez [Faire correspondre la version de `sessionwiki`](#faire-correspondre-la-version-de-sessionwiki)). Les
onglets et la navigation entre les lignes continuent de fonctionner pendant la construction de l'index.

### L'onglet Archivées

Le dernier onglet de la boîte de dialogue, **Archivées**, liste les sessions dont la copie active de Mjolnir a
disparu mais dont l'index de l'historique possède encore la conversation. Le volet situé sous
la liste affiche un aperçu de la conversation de la session sélectionnée. La visionneuse web offre la
même recherche, la même section Archivées, le même aperçu et le même bouton Restaurer.
Faites défiler l'aperçu avec la molette ou en cliquant et en faisant glisser sa barre de défilement.
Lorsque la recherche a des résultats dans les transcriptions, utilisez les flèches haut et bas à côté du nombre de
résultats pour passer au résultat précédent ou suivant ; `N` et `n` fonctionnent aussi depuis la liste.

### Restaurer

Appuyer sur Enter sur une ligne archivée, ou sur **Restaurer** dans la visionneuse, démarre une nouvelle
session et lui transmet un résumé compacté de l'ancienne conversation comme contexte caché
du premier prompt — le même compactage que celui qu'utilise Mjolnir lorsqu'une session est déplacée
d'un harness à l'autre. La nouvelle session conserve le titre de la session archivée. Elle s'ouvre
dans le dépôt source de l'ancienne copie de travail gérée de la session archivée, sauf si vous
nommez un autre répertoire de projet. Il s'agit d'une nouvelle session, et non d'une résurrection : il n'y a
aucun point de contrôle à restaurer, l'espace de travail repart donc de zéro et seule la
conversation est reprise. Une session archivée sans prompt de l'utilisateur ne peut pas être
restaurée.

### Ce que l'archivage supprime et conserve

Avec `archive_after_days = N`, la tâche horaire supprime la copie propre à Mjolnir d'une
session suspendue depuis plus de N jours, mais seulement après avoir confirmé que l'index de l'historique contient
sa conversation. Elle supprime l'enregistrement de la session, l'archive du point de contrôle et les
images jointes de la session. Pour les clones indépendants, elle ne le fait que lorsque le
point de contrôle vérifié n'a ni fichiers non commités ni stashes et que chaque commit
et chaque référence enregistrés ont été confirmés sur le dépôt distant de push configuré. Une branche ayant fait l'objet d'un push peut
être archivée même si elle n'a pas été fusionnée. Un état de publication inconnu conserve le
point de contrôle. Les anciennes sessions à arbre de travail lié conservent leur branche selon l'ancienne
règle. Une session ayant un
sous-agent enfant qui n'est pas prêt à être archivé attend le passage suivant. Laissez
`archive_after_days` non défini pour conserver toutes les sessions indéfiniment.

### Faire correspondre la version de `sessionwiki`

Mjolnir embarque son propre portage de SessionWiki et écrit dans votre index
SessionWiki ordinaire. L'outil en ligne de commande `sessionwiki` que vous installez doit être de la même version.
SessionWiki reconstruit son cache de recherche lorsque la version de schéma du fichier diffère
de celle qu'attend le programme. Vos étiquettes, notes, résumés et sessions
archivées survivent à une reconstruction, mais la réindexation prend plusieurs dizaines de minutes sur un corpus
volumineux.

Lorsqu'un SessionWiki plus ancien a écrit l'index, Mjolnir le reconstruit dans sa propre
version et affiche la progression de la synchronisation pendant cette opération. Une commande `sessionwiki`
antérieure à 0.34.1 le reconstruit à l'inverse la prochaine fois qu'elle s'exécute : les deux
réindexent donc tout à tour de rôle jusqu'à ce que vous mettiez à niveau la commande. Lorsqu'un SessionWiki
plus récent a écrit l'index, Mjolnir n'y touche pas et la recherche reste fermée
jusqu'à ce que vous mettiez à niveau Mjolnir.

Le portage de ce build suit le crate `brokk-sessionwiki`, version 0.34.30. Installez
l'outil correspondant avec :

```sh
cargo install --locked brokk-sessionwiki@0.34.30
```

Si vous avez installé le paquet `sessionwiki` pour un build antérieur de Mjolnir, supprimez-le
d'abord avec `cargo uninstall sessionwiki` ou
`npm uninstall --global @youdie006/sessionwiki`. Les deux paquets installent une commande
nommée `sessionwiki`.

## Récupérer un worker orphelin

Si l'hôte du contrôleur plante ou si son état est perdu, un worker géré en conteneur ou EC2 peut encore être actif sans enregistrement de session correspondant. Recherchez ces ressources :

```sh
mj recover scan
mj recover scan --json
```

L'analyse ne liste que les workers créés par cette instance de Mjolnir. Deux instances qui partagent un hôte cible, comme une `--instance` de QA et votre configuration par défaut, ne voient jamais les workers l'une de l'autre, sauf si vous passez `--all-instances`, qui liste aussi les workers de builds plus anciens qui ne portent aucune marque d'instance. Adopter ou détruire un tel worker nécessite la même option.

Adoptez une ressource après avoir vérifié les ID de session et de cible qu'elle signale :

```sh
mj recover adopt --session <session-id> --target <target-id>
```

Seuls les anciens workers current-v1 sans marqueurs de propriété ont besoin de `--profile` et de `--bundle`. Pour supprimer plutôt un orphelin, `mj recover destroy` exige deux fois l'ID exact de la session — une fois avec `--session` et une fois avec `--confirm`. Cette voie détruit la ressource gérée et ne doit être utilisée qu'après avoir vérifié qu'elle n'est pas récupérable.

Après une mise à niveau de Mjolnir, les workers actifs sont remplacés à leur prochain moment de repos, lorsqu'aucun prompt, aucune commande shell ni aucun travail en file d'attente n'est actif. Une session continuellement occupée conserve son worker d'origine jusqu'à ce qu'elle soit au repos ou suspendue.

Poursuivez avec [Durabilité et récupération](/fr/durability/) pour les garanties des archives, ou avec [le dépannage](/fr/troubleshooting/) lorsqu'un lancement, un point de contrôle ou une reprise échoue.

Consultez [Utilisation et quota](/fr/usage-and-quota/) pour les détails du tableau de bord et de la planification.

## Récupération de quota

Lorsqu'un tour se termine sur une limite d'abonnement, Mjolnir reprend la session une minute après la réinitialisation de la limite, en envoyant un prompt fixe qui demande à l'agent de poursuivre le travail que vous avez déjà demandé. Cela s'applique aussi aux tours que l'agent a démarrés de lui-même, ainsi qu'aux sessions dont du travail en arrière-plan est encore en cours. Si la limite d'utilisation a arrêté un objectif Codex, Mjolnir reprend l'objectif à la place. Un objectif qui a épuisé son propre budget de jetons n'est jamais repris automatiquement ; reprenez-le vous-même. Une nouvelle saisie de votre part ou l'interruption de la session annule une récupération en attente.

La session affiche **Vérification du quota** pendant que Mjolnir détermine l'heure de réinitialisation. La récupération de quota s'appuie sur le classifieur Jev pour reconnaître un arrêt dû au quota : elle suit donc l'interrupteur **Paramètres → Confidentialité → Jev (service hébergé)**. Avec `[jev] enabled = false`, elle ne s'exécute pas. Elle ignore les sessions enfants. Les workers antérieurs au protocole de relais 25 ne sont pas récupérés automatiquement tant qu'ils n'ont pas été remplacés.

L'action d'API `set-container-settings` accepte `resource_allocation`, par exemple
`{"kind":"container","cpus":4,"memory_bytes":8589934592}`, avec `session_id`
et `mounts`. Les anciens champs de chaîne `cpus` et `memory` sont refusés.
