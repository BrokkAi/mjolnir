---
title: Priorité et cartes de décision
description: Trier les cartes de décision et les notifications dans Priorité, avec Web Push et la prise en charge de l'absence.
sourceHash: "ec910180715e"
---

**Priorité → Activité** affiche jusqu’à 1 000 événements dans l’ordre où le démon les reçoit. Les nouveaux apparaissent en bas et remplacent les plus anciens quand la liste est pleine.

Activité enregistre ce que publie le démon. Si une demande s’ouvre et se ferme pendant que le démon est déconnecté du processus de travail et qu’il ne la voit jamais, elle ne figurera pas dans Activité après la reconnexion.

Le terminal, l’application de bureau, l’[interface web](/fr/web-viewer/) et le téléphone partagent le compteur. Ouvrir Activité marque les événements jusqu’au dernier affiché comme vus sur tous les appareils. Les réponses importantes restent visibles même après un redémarrage. Ouvrir une conversation efface uniquement sa marque de messages non lus.

Les questions, les demandes de saisie, les travaux terminés et les échecs restent dans Activité quand leurs commandes disparaissent. Répondre à une carte de décision ajoute une entrée avec le titre, votre choix et votre note éventuelle. Fermer une carte ajoute aussi une entrée.

**Décisions** regroupe les cartes ouvertes, les demandes et les travaux terminés par session. Le signe `?` indique une demande explicite, y compris celle d’un sous-agent. Les réponses qui ressemblent à des questions portent un `!` jusqu’à la consultation d’Activité. L’écran d’absence affiche les sessions de Décisions qui attendent votre réponse.

Ouvrir la session depuis un avis de fin de travail efface uniquement cet avis. L’événement reste dans Activité.

Couper les notifications d’une session retire ses mises à jour. Seules les nouvelles apparaissent après la réactivation. Les points de contrôle de relecture restent visibles.

## Cartes de décision

Les agents de premier niveau utilisent `propose_decision` pour présenter un titre immuable et d'une à neuf options assorties de leurs conséquences, une recommandation affirmée, du Markdown structuré et des tableaux comparatifs, ainsi que des questions de contexte préchargées avec leurs réponses et leurs sources. `append_decision_context` ajoute des éléments ou des questions-réponses sans modifier les options ; `withdraw_decision` retire une carte. Pour un point d'étape de relecture en pause, l'agent propose une carte dont les options sont adaptées aux constats ; la retirer laisse la relecture en pause jusqu'à ce qu'une carte de remplacement reçoive une réponse. Les sous-agents gérés et les orchestrateurs ne reçoivent pas ces outils : ils font le point avec leur agent principal.

Choisissez une option, envoyez une réponse rapide en ligne ou fermez une carte qui le permet. La réponse entre dans la boîte aux lettres durable de la session comme une saisie utilisateur de confiance : elle atteint un agent en cours d'exécution à sa prochaine limite d'outil lorsque des hooks sont configurés, ou réveille immédiatement une session inactive. Les agents peuvent poursuivre un travail indépendant pendant que vous décidez. Les cartes de décision fonctionnent indépendamment du classifieur de tours GLiDE.

Lors d’un point d’étape, **Demander (maintenir la pause)** envoie votre réponse rapide sous forme de question et garde la carte ouverte. L’agent peut y ajouter sa réponse. Dans le terminal, Alt+k pose la question même si une option est sélectionnée. **Guider et reprendre** envoie une instruction et débloque la relecture. Entrée confirme l’option sélectionnée dans le terminal ou, sans sélection, envoie la réponse et relance la relecture.

## Priorité dans le terminal et l'interface web

Priorité est épinglée en haut de la liste Sessions du terminal. Cliquez sur le compteur pour ouvrir **Activité** et le remettre à zéro ou sur l’aperçu des décisions pour ouvrir **Décisions**. Sa vue en pleine hauteur vous permet de faire défiler le flux Activité ou Décisions, de répondre en ligne ou d'aller à la session. Dans le terminal, `Alt+a` change d'onglet et `Alt+[` / `Alt+]` parcourent les événements de l’onglet actuel. La navigation de l'interface web ouvre **Priorité** à `/#priority` ; `/#notifications` et `/#notifications/<id>` restent des alias transparents pour les favoris et les URL de Web Push. Utilisez **Fermer l’échec** pour retirer un échec sans répondre à une demande en attente.

Le parcours d'attention `prefix+o` sélectionne d'abord les échecs, puis les sessions injoignables, les sessions qui attendent une saisie, les mises à jour importantes et les réponses non lues, dans tous les espaces de travail. **Paramètres → Avancé → Ordre des sessions → Priorité** est une disposition distincte de la liste des sessions.

## Alertes du terminal

Dans le tableau de bord du terminal, ouvrez **Paramètres → Notifications**. Ces valeurs se trouvent dans `config.toml` sous `[notify]` :

```toml
[notify]
mode = "terminal"       # "off", "terminal", or "system"
bell = true
delay_seconds = 2
title = true
```

`mode = "terminal"` est la valeur par défaut et utilise la sonnerie du terminal. Elle fonctionne via SSH et via les multiplexeurs de terminal qui laissent passer la sonnerie. `mode = "system"` utilise l'outil de notification du système d'exploitation local : `osascript` sous macOS, `notify-send` sous Linux ou une notification toast PowerShell sous Windows. `mode = "off"` désactive ces alertes du client de terminal. `bell` contrôle la sonnerie indépendamment, y compris le fait qu'elle accompagne ou non une notification système. `delay_seconds` est le nombre de secondes pendant lesquelles une session doit continuer à demander votre attention avant qu'une alerte soit émise ; le délai par défaut écarte les demandes auxquelles l'agent répond lui-même. `title` contrôle indépendamment les nombres d'éléments en attente et non lus dans le titre de la fenêtre du terminal, y compris lorsque `mode` est désactivé.

Ces alertes appartiennent au client de terminal attaché. Elles ne modifient ni [Priorité](#priorité-dans-le-terminal-et-linterface-web), ni l'attention gérée par le démon, ni les abonnements push du navigateur.

## S'absenter

Choisissez **S'absenter** dans la palette de commandes (ou **S'absenter** dans Priorité de l'interface web, ou dans la barre de titre de l'[application de bureau](/fr/desktop/#sabsenter)) pour définir sur absent la présence de l'opérateur, gérée par le démon. La présence est conservée dans la base de données du démon : fermer la fenêtre du terminal ou l'onglet du navigateur ne l'efface donc pas. Pendant votre absence, un agent qui pose une question ou a besoin d'une autorisation est invité à poursuivre un travail utile si possible. S'il répète la même demande, celle-ci vous attend et apparaît dans l'écran d'absence. À votre retour, revenez depuis l'écran d'absence, désactivez l'absence dans Priorité de l'interface web, ou exécutez `mj daemon afk off`.

Vous pouvez régler **Paramètres → Avancé → Absent automatiquement après (minutes)**, ou `advanced.auto_afk_minutes` dans `config.toml`. Sa valeur par défaut est `0`, ce qui désactive l'absence automatique. Une valeur positive active l'absence après ce nombre de minutes sans saisie signalée de l'opérateur. Le tableau de bord du terminal, l'interface web et l'application de bureau signalent l'activité tant qu'ils sont ouverts : toute pression de touche, tout clic, tout collage ou toute saisie dans ces interfaces réinitialise le minuteur. Pour modifier la présence du démon depuis un script, utilisez `mj daemon afk on`, `mj daemon afk off` ou `mj daemon afk status`.

Les cartes de décision ouvertes restent ouvertes en mode absent. Les agents principaux reçoivent des avis de confiance `OperatorAway` et `OperatorBack` et peuvent choisir une option par défaut réversible lorsque c'est approprié. L'absence ne coupe pas les notifications. Les demandes qui vous attendent apparaissent toujours dans les vues Priorité du terminal et du web. Pendant votre absence, le worker répond à la première question ACP ou demande d'autorisation de chaque type et demande à l'agent de continuer, même lorsque Jev est désactivé. Jev est consulté pour les questions suivantes afin de déterminer si une nouvelle question diffère d'une question déjà traitée ; lorsque Jev est désactivé, les demandes suivantes vous attendent.

## Web Push

Web Push envoie une notification au navigateur ou à l'appareil lorsqu'une session demande votre attention, même lorsque l'interface web n'est pas ouverte. Activez-le depuis la bannière push dans **Priorité** ou dans **Paramètres → Notifications**. Chaque profil de navigateur et chaque appareil a son propre abonnement. Dans Paramètres, vous pouvez désactiver l'abonnement de l'appareil actuel ou lui envoyer une notification de test. L'état indique si ce navigateur a l'autorisation, un abonnement actif et une voie de distribution qui fonctionne. Fermer la bannière masque seulement la proposition ; cela n'abonne pas l'appareil et ne désactive pas le push.

Web Push exige un contexte de navigation sécurisé, les API Notifications et Push du navigateur, et un service worker actif. Utilisez HTTPS ; le navigateur peut considérer comme sécurisé le HTTP simple sur l'adresse de bouclage uniquement sur ce même appareil, ce qui ne rend donc pas sécurisée la connexion d'un téléphone distant. Un certificat HTTPS Tailscale ou un certificat TLS configuré explicitement fournit HTTPS aux appareils distants. Sous iOS, ouvrez le site dans Safari, utilisez **Sur l'écran d'accueil** et activez les notifications depuis l'application web installée.

Une notification push ouvre la session correspondante dans l'interface web. Si l'interface web est déjà ouverte, le clic lui donne le focus et navigue à l'intérieur de l'application, ce qui préserve un brouillon non envoyé.

## Suppression, confidentialité et dépannage

`[notify]` contrôle les alertes du client de terminal. Il n'active ni ne désactive Web Push. L'activation de Web Push et l'autorisation du navigateur sont propres à chaque appareil. `mj new --ignore-notifications` (aussi disponible sous la forme **Démarrer avec les notifications ignorées** lors de la création d'une session) supprime les notifications de cette session ; il ne suspend pas la session et ne l'empêche pas de demander une saisie.

Le démon crée et stocke sa clé privée de signature VAPID dans son répertoire de données local. Il stocke l'endpoint Web Push et les clés de chiffrement de chaque navigateur dans sa base de données locale afin de pouvoir distribuer des messages push chiffrés. La charge utile chiffrée contient un titre, un court corps de message, un lien vers la session dans l'interface web et des identifiants servant à mettre à jour la notification correspondante. Le service push du navigateur voit l'endpoint de destination et les métadonnées de distribution ; la charge utile Web Push est chiffrée pour l'abonnement du navigateur. Traitez la base de données du démon et l'abonnement du navigateur comme sensibles. L'ensemble des périmètres de confiance et des flux de données est décrit dans [Sécurité](/fr/security/).

Si les alertes n'arrivent pas :

- Pour la sonnerie du terminal ou une alerte de bureau, vérifiez **Paramètres → Notifications**, les autorisations de notification du terminal ou du système d'exploitation, et si un multiplexeur de terminal ou un terminal distant laisse passer les événements de sonnerie. `mode = "system"` exige aussi que l'outil de la plateforme soit disponible.
- Pour le push, ouvrez **Paramètres → Notifications → Notifications push** et vérifiez l'état. Utilisez **Envoyer un test** pour distinguer un problème de distribution d'une alerte de session absente. Si l'autorisation du navigateur est refusée, autorisez d'abord les notifications dans les paramètres de site de ce navigateur.
- Vérifiez que la page est chargée en HTTPS pour les appareils distants. Une adresse locale `http://127.0.0.1` n'est utilisable que par un navigateur sur le contrôleur ; elle ne fournit pas d'accès distant sécurisé. Consultez [Accès à l'interface web](/fr/web-viewer/) pour la configuration de HTTPS et de Tailscale.
- Sous iOS, utilisez l'application web de l'écran d'accueil. Un onglet Safari ordinaire ne fournit pas la prise en charge du push nécessaire.
- Vérifiez l'état de Jev si une demande ambiguë, uniquement textuelle, n'a pas été classée comme demandant votre attention. Les formulaires explicites et les échecs enregistrés ne dépendent pas de Jev. Consultez [Sessions](/fr/sessions/) et [Dépannage](/fr/troubleshooting/).

Pour le schéma de configuration complet, consultez [Configuration](/fr/configuration/) ; pour savoir comment l'accès par navigateur est sécurisé, consultez [Interface web](/fr/web-viewer/).
