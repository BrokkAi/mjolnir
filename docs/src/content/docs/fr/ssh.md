---
title: "Machines SSH : environnements d'exécution bare et conteneur"
description: "Configurer et vérifier les machines SSH ainsi que les environnements d'exécution bare et conteneur qui s'y exécutent."
sourceHash: "29627adfc015"
---

Une machine SSH est un hôte distant déclaré sous `[machines.<id>]` avec `kind = "ssh"`.
Quatre environnements d'exécution peuvent s'y exécuter :

- `bare` — utilise un répertoire de projet Git existant sur la machine distante.
  **Créer une copie de travail isolée** choisit un clone propre à la session sous
  `.mj/clones/<session-id>` au lieu d'utiliser directement le répertoire sélectionné.
- `podman` — démarre un conteneur sans root sur une machine Linux distante
  (le même modèle que sur cette machine, simplement atteint via SSH) et y exécute la
  session.
- `docker` — utilise le démon Docker Linux de l'hôte distant ; consultez
  [Docker pour Mjolnir](/fr/docker/).
- `apple-container` — exécute l'environnement de conteneurs Linux d'Apple sur un Mac
  Apple silicon ; consultez [Apple container](/fr/apple-container/).

Les quatre font appel à la CLI `ssh` locale plutôt qu'à une bibliothèque SSH.

## Partager les connexions par hôte

Le provisionnement d'une session exécute de 15 à 25 commandes `ssh` et `scp` sur le même
hôte, et chaque session attachée garde un processus `ssh` supplémentaire ouvert pour son
relais. Sous unix, Mjolnir les exécute comme des sessions sur un petit nombre de connexions partagées
déjà authentifiées (« maîtres ») au lieu de laisser chaque commande
payer sa propre négociation.

Un `sshd` limite le nombre de sessions sur une connexion avec `MaxSessions` (valeur
d'origine 10 ; certains hôtes la portent à 64 ou 200). Mjolnir ne compte pas les sessions et ne
devine pas ce nombre, car c'est le serveur qui en décide et d'autres processus qui partagent
les mêmes sockets de contrôle (un démon qui se chevauche pendant une mise à niveau, `mj doctor`,
la complétion par Tab) utilisent des sessions que Mjolnir ne peut pas voir. Il enregistre seulement quels
maîtres il a ouverts pour un hôte et si chacun est vivant.

Le placement est un parcours. Une commande démarre sur le maître qui a démarré le plus récemment
une session pour cet hôte (un hôte commence avec le maître 0), et lorsque `sshd` refuse
la session de la commande, Mjolnir exécute aussitôt la même commande sur le maître
suivant qu'il n'a pas encore essayé pour cette commande, en bouclant sur les maîtres
existants. Ce n'est que lorsque la commande a essayé tous les maîtres qu'elle en ouvre un nouveau.
La commande refusée n'a jamais démarré : la relancer est donc sans risque, et le parcours
met fin à la nouvelle tentative sans délai ni tentative consommée. Le maître de départ n'est qu'une
indication : une indication périmée coûte quelques refus de plus, jamais un échec. Les autres
processus trouvent les mêmes maîtres par le nom de leur socket : ils les parcourent donc de la même
façon.

Un maître que Mjolnir vient d'ouvrir doit accepter une session avant que quoi que ce soit
d'autre ne l'utilise : Mjolnir y exécute donc d'abord `true`, pendant que les verrous d'ouverture sont
détenus. Un serveur qui refuse même cette session n'autorise pas du tout les sessions partagées
(`MaxSessions 0` dans `sshd_config`). Mjolnir ferme alors le maître et
fait échouer la commande avec une erreur qui nomme l'hôte et le paramètre, au lieu
d'ouvrir des maîtres les uns après les autres ou de se connecter directement. Pour continuer, définissez
`MaxSessions` à 1 ou plus sur cet hôte, ou définissez `MJ_SSH_CONTROL_MASTER=off` pour
donner à chaque commande sa propre connexion. L'ancien
paramètre `MJ_SSH_SESSIONS_PER_CONNECTION` est ignoré.

### Le marqueur de démarrage

Chaque commande distante que Mjolnir envoie via `ssh`, sur un maître partagé ou sur sa
propre connexion, commence par afficher la ligne `MJOLNIR-SSH-SESSION-STARTED` sur
stdout (`printf '%s\n' '...'; <command>`, sous forme de ligne de commande pour le shell de connexion
du compte). Mjolnir retire cette ligne avant que tout appelant ne voie la sortie, et
la considère comme la preuve que la commande a démarré. Une session dont la sortie stdout s'est terminée
sans un seul octet n'a jamais démarré sa commande, et un refus (code de sortie
255 avec la sortie stderr d'un refus `MaxSessions` ou d'un refus avant authentification) n'est alors qu'un
refus. Une session qui a affiché quoi que ce soit, marqueur compris, n'est jamais
relancée, même si elle se termine ensuite avec le code 255 parce que la connexion est tombée : elle a peut-être
déjà modifié quelque chose. La seule incertitude restante est une connexion
qui meurt après que le shell distant a affiché le marqueur, mais avant que le marqueur
n'atteigne Mjolnir ; une telle commande est considérée comme n'ayant jamais démarré.

Une commande qui reçoit en flux une entrée de l'appelant (un envoi par l'entrée standard,
un point de contrôle, un relais sur le nœud) ne lit pas cette entrée, et n'en écrit rien
vers `ssh`, tant que le marqueur n'est pas arrivé. Une session refusée n'en perd donc
rien, et Mjolnir relance la commande avec la même entrée. Cela exige un hôte
dont le shell de connexion peut exécuter la ligne de commande que Mjolnir envoie déjà ; un hôte qui
n'exécute qu'une commande forcée et n'exécute jamais la ligne retiendrait l'entrée transmise en flux
jusqu'à la fin de `ssh`.

Les commandes suivantes ne portent pas le marqueur et conservent l'ancienne règle (le refus est jugé
sur le seul code de sortie et la seule sortie stderr) : `scp` ; `ssh -O check` et l'ouverture du maître
(`-f -N`), qui n'exécutent aucune commande distante ; la complétion par Tab distante ; et l'enveloppe
shell que `mj move` donne à `rsync --rsh`, car rsync lit la sortie stdout de ce `ssh`
comme son propre protocole. `mj move` relance tout le rsync lorsque les
messages `ssh` que rsync relaie sur stderr révèlent un refus : un transfert est
idempotent et reprend à partir de ses fichiers partiels, et la tentative suivante passe au
maître suivant (ou attend, en cas de refus avant authentification) comme n'importe quelle autre
commande.

Mjolnir ouvre explicitement chaque maître avec `ssh -f -N -o ControlMaster=yes
-o BatchMode=yes -o ControlPersist=60` et le confirme avec `ssh -O check`.
Toutes les autres commandes s'exécutent ensuite avec `ControlMaster=no`, le `ControlPath`
du maître et `ProxyCommand=false`. Cette combinaison ne peut utiliser que le
maître : si le maître a disparu, la commande échoue aussitôt avec le code de sortie 255
au lieu d'ouvrir discrètement sa propre connexion. Mjolnir vérifie alors de nouveau le maître,
le rouvre et relance la commande. Si un maître ne peut pas du tout être ouvert,
la commande échoue avec une erreur qui nomme l'hôte et cite le propre message
de `ssh`. Un maître se termine 60 secondes après la fermeture de sa dernière session : des
processus `ssh` peuvent donc survivre au démon pendant ce délai.

Les sockets de contrôle se trouvent dans `$XDG_RUNTIME_DIR/mjolnir/<instance>/` lorsque cette
variable est définie, et dans `<data dir>/ssh/` sinon. `<instance>` vaut
`default` pour l'instance par défaut, le nom donné à `--instance`, et un
hachage de 16 caractères du répertoire de données lorsque seul `MJ_DATA_DIR` est défini.
Chaque instance a son propre répertoire : deux démons ne partagent donc jamais un maître. Un socket est nommé `<hash>-<shard>`, où le
hachage couvre la destination et vos `extra_args`, et où le numéro de fragment compte
les maîtres de cet hôte à partir de 0. Un fichier `<hash>-<shard>.lock` placé à côté de chaque
socket fait que les processus d'une même instance (par exemple l'ancien et le nouveau
démon pendant un redémarrage) vérifient et ouvrent ce maître à tour de rôle, si bien
qu'ils n'en ouvrent jamais deux. Le chemin du socket est la valeur d'une option `ssh`, que
`ssh` découpe sur les espaces : un chemin contenant une espace ou un `%` est donc mis entre guillemets et
échappé pour l'analyseur propre à `ssh` : macOS conserve ses données dans
`~/Library/Application Support/mjolnir`, et cette espace terminerait sinon
l'option prématurément et ferait refuser à `ssh` toute la ligne de commande. Mjolnir crée
le répertoire avec le mode
`0700`. S'il ne le peut pas, ou si le chemin du socket est trop long pour une adresse de socket
unix, chaque commande ouvre plutôt sa propre connexion. Les commandes qui partagent
un maître partagent aussi son sort : si la connexion sous-jacente tombe, chaque
session qui l'utilise échoue en même temps.

Deux types de commande ne font jamais que *réutiliser* un maître et n'en créent jamais : les
sondes de validation des cibles (y compris la sonde de connectivité de `mj doctor`) et la
complétion par Tab distante. Elles définissent un `ConnectTimeout` court et un keepalive
qui abandonne au premier échec afin d'échouer rapidement au lieu de bloquer l'interface, et un maître
doté de ces paramètres ferait tomber toutes les sessions ultérieures après un blocage de
quelques secondes. Elles portent `ControlMaster=no` et le chemin d'un maître :
elles le rejoignent donc lorsqu'il est actif et ouvrent sinon leur propre connexion
directe. Une sonde parcourt les maîtres comme n'importe quelle autre commande : `mj doctor` et la complétion par Tab
commencent au maître 0 dans leur propre processus, et lorsque le serveur refuse la sonde
parce que le maître est plein, la tentative suivante essaie le socket du maître suivant,
qu'elle rejoint si un processus l'a ouvert et sinon se connecte directement. Une sonde
n'ouvre jamais de maître.

Chaque refus se produit avant le démarrage de la commande distante : Mjolnir relance donc la
commande. Les règles dépendent de ce que dit le refus :

- Une session que `sshd` refuse sur un maître (`MaxSessions`) passe aussitôt au maître
  suivant, sans attente et sans tentative consommée. Elle n'est journalisée qu'au niveau
  debug. Si une commande n'a pas de maître partagé à parcourir (vos propres
  `extra_args` configurent le partage), elle fait jusqu'à trois tentatives avec un délai
  croissant, puis journalise un avertissement qui mentionne « refused another session on a shared
  connection (MaxSessions) ».
- Une connexion fermée avant l'authentification (`MaxStartups`) signifie que `sshd` est actif
  et demande au client de revenir plus tard. Mjolnir attend et réessaie sur le
  même maître (qu'il vérifie d'abord, car le maître a pu mourir),
  avec un délai croissant et aléatoire de quelques secondes au plus, jusqu'à ce que la commande
  passe, que l'opération soit annulée ou qu'elle atteigne sa propre échéance. Chaque
  nouvelle tentative est journalisée comme un avertissement, et dès qu'une commande a été refusée pendant plus d'une
  minute, Mjolnir journalise un avertissement supplémentaire qui le signale. Quelques chemins internes ne peuvent pas
  être annulés (par exemple certains nettoyages après la destruction d'une session) ; ils
  s'arrêtent après trois tentatives.

Les lectures Git propres au tableau de bord pour l'en-tête de la conversation, la sonde de capacité
et la connexion de relais vers le worker de chaque session réessaient de la même façon, tout comme
les commandes qui reçoivent en flux une entrée de l'appelant. Une commande que le démon exécute sur
son nœud est relancée sur le nœud, là où se trouve la connexion : le nœud loue
la session, retient l'entrée du démon jusqu'au démarrage de la commande et sa sortie
stderr jusqu'à ce que la commande ait démarré ou que sa fin soit classée, et
abandonne la sortie stderr d'une tentative refusée : le démon ne voit donc qu'une exécution. La préparation d'une telle
session sur le nœud (l'ouverture de son maître) réessaie après un refus avant authentification
jusqu'à ce qu'elle réussisse ou que le démon annule le flux.

Si les `extra_args` de la cible définissent déjà `ControlMaster`, `ControlPath` ou
`-S`, Mjolnir n'ajoute aucune option de partage pour cette cible et vous laisse
gérer le partage. Un hôte de rebond `-J` dans `extra_args` est utilisé lors de l'ouverture
d'un maître. Pour désactiver complètement le partage, définissez `MJ_SSH_CONTROL_MASTER=0` (`off`,
`false` et `no` fonctionnent aussi) dans l'environnement du démon ; chaque commande
ouvre alors sa propre connexion. Le partage n'existe que sous unix ; OpenSSH pour Windows ne
l'implémente pas.

## Concurrence des connexions

Mjolnir n'impose pas de plafond côté client au nombre de commandes ou de
connexions SSH simultanées. Sous Unix, les commandes utilisent normalement des canaux sur une connexion
OpenSSH partagée ; seule l'ouverture d'une connexion s'authentifie et compte dans le
`MaxStartups` du `sshd` distant. Lorsqu'un serveur refuse une connexion avant
l'authentification, Mjolnir reconnaît le refus et relance l'invocation jusqu'à ce
qu'elle passe ou que l'opération soit annulée, car la commande distante ne s'est jamais exécutée. Sur les plateformes sans
partage de connexions, les commandes ouvrent leur propre connexion et utilisent la même relance après refus.

## Prérequis à mettre en place à la main

- **Un accès SSH par clé qui fonctionne de manière non interactive.** Mjolnir exécute `ssh` sans
  pseudo-terminal et ne demande ni mot de passe ni phrase secrète : l'utilisateur
  cible doit donc déjà accepter votre clé sans interaction (une clé déverrouillée,
  `ssh-agent`, ou une clé sans phrase secrète).

  C'est le démon qui exécute `ssh`, pas le client : il doit donc pouvoir joindre l'agent. Un
  client local envoie son `SSH_AUTH_SOCK` actuel avec chaque requête d'API, et
  le démon l'utilise tant qu'il s'agit d'un socket actif appartenant à cet utilisateur ; un agent qui
  démarre après le démon est donc pris en compte sans redémarrage. Un démon
  qui démarre avant qu'un agent existe (à la connexion, par exemple) a tout de même besoin d'un
  chemin qui ne change pas : donnez à l'agent un socket stable, comme le
  `ssh-agent.socket` de systemd (`$XDG_RUNTIME_DIR/ssh-agent.socket`), ou redémarrez
  le démon une fois depuis un shell qui a accès à l'agent. Un démon sur un autre hôte
  (un démon placé via SSH ou un démon en conteneur) utilise l'agent de son propre hôte, pas
  celui du client.
- **Une politique de clés d'hôte que vous avez choisie.** Par défaut, Mjolnir passe
  `-o StrictHostKeyChecking=accept-new` : `ssh` fait confiance à une clé d'hôte qu'il n'a jamais
  vue et l'enregistre dans `known_hosts`, et refuse une clé qui a changé.
  Mjolnir ne gère pas `known_hosts` autrement. Pour exiger que la clé
  figure déjà dans `known_hosts`, ajoutez l'option aux `extra_args` de la machine :

  ```toml
  [machines.builder]
  kind = "ssh"
  host = "builder"
  extra_args = ["-o", "StrictHostKeyChecking=yes"]
  ```

  OpenSSH utilise la première valeur qu'il voit pour une option, et Mjolnir place
  `extra_args` avant ses propres valeurs par défaut : ce paramètre l'emporte donc. Il en va de même
  pour `UserKnownHostsFile` et toute autre option. Définir
  `StrictHostKeyChecking yes` dans `~/.ssh/config` ne suffit pas : les options de
  la ligne de commande remplacent le fichier de configuration. Ajoutez d'abord la clé d'hôte, par
  exemple avec `ssh-keyscan <host> >> ~/.ssh/known_hosts` après avoir
  vérifié l'empreinte de la clé.
- Pour un environnement d'exécution bare : **un projet Git distant existant avec un `HEAD` valide.** L'utilisateur
  SSH doit pouvoir créer `.mj/clones/` sous le
  dépôt lorsque **Créer une copie de travail isolée** est sélectionné. Les modifications non commitées
  de la source ne sont pas copiées dans ce clone.
- Pour un environnement d'exécution Podman : **Podman sans root sur l'hôte Linux distant**, qui remplit les mêmes
  postconditions que celles que Mjolnir attend en local. Consultez [Podman pour Mjolnir](/fr/podman/) — l'hôte
  distant a besoin de Podman 4.0 ou plus récent et de la même configuration des espaces de noms
  utilisateur sans root qu'un hôte Podman local.
- Pour un environnement d'exécution Apple container : **le paquet `container` signé d'Apple, macOS 26
  ou plus récent, et Apple silicon**. Suivez les [instructions
  d'installation officielles](https://github.com/apple/container#initial-install) sur le Mac.
  Mjolnir démarre le service et installe le noyau par défaut si nécessaire au lancement.
  Mjolnir exécute `container` avec le `PATH` système du Mac issu de `/etc/paths`,
  qui inclut `/usr/local/bin`, où le paquet l'installe : le compte
  SSH n'a donc besoin d'aucune configuration de shell. Mjolnir vérifie ces mêmes commandes
  avant de proposer ou de lancer l'environnement d'exécution.

## Configuration des machines et des environnements d'exécution

L'hôte SSH correspond à une entrée `[machines.<id>]`, et chaque environnement d'exécution qui s'y trouve nomme cette
machine. Les sessions s'exécutent sur des environnements d'exécution : une machine sans environnement d'exécution n'est donc pas proposée
comme cible de session.

Vous n'avez pas à écrire vous-même les environnements d'exécution. À chaque démarrage de `mj` et à chaque
ouverture du sélecteur de nouvelle session ou de reprise, Mjolnir demande à chaque machine ce
qu'elle peut exécuter, avec un seul appel SSH par machine qui exécute toutes les vérifications puis
se déconnecte, et ajoute chaque environnement d'exécution qu'elle peut désormais exécuter : un environnement `bare` portant le nom de
la machine lorsque l'hôte est sous Linux ou macOS en x86_64 ou arm64,
`<machine>-podman` et `<machine>-docker` pour chaque moteur qui passe la même
vérification qu'un lancement, et `<machine>-apple-container` lorsque la machine est
un macOS 26 ou plus récent sur Apple silicon avec une installation d'Apple container fonctionnelle. Cela
couvre aussi les machines qui ont déjà des environnements d'exécution : un Docker installé plus tard sur un
hôte que vous utilisez déjà apparaît donc sans aucune configuration. Paramètres › Environnements d'exécution › Détecter les environnements d'exécution lance les vérifications à la demande. Un environnement d'exécution
dont la machine n'a pas répondu, ou dont le moteur a cessé de fonctionner, est écarté
des sélecteurs et nommé sous la liste avec la raison. Une machine qui répond
sans rien d'utilisable, ou ne répond pas, ne conserve aucun environnement d'exécution ; Paramètres ›
Machines, le sélecteur de nouvelle session et `mj doctor` en indiquent la raison, avec la correction. Pour conserver
un environnement d'exécution dont vous ne voulez pas, définissez `enabled = false` sur celui-ci (ou décochez Activé dans
Paramètres › Environnements d'exécution) : la détection n'ajoute jamais un type que la machine a déjà
configuré. Pour cesser complètement d'utiliser un hôte, retirez la machine.

Les clés de la machine sont :

| Clé | Obligatoire | Remarques |
| --- | --- | --- |
| `kind` | oui | `ssh`. |
| `host` | oui | Destination SSH : nom d'hôte, adresse IP ou alias de votre configuration SSH. |
| `user` | non | Utilisateur de connexion SSH ; omettez-le pour utiliser votre configuration SSH ou la valeur par défaut. |
| `identity_file` | non | Chemin de la clé privée. |
| `extra_args` | non | Arguments supplémentaires pour chaque invocation de `ssh` vers cette machine. Ils précèdent les options propres à Mjolnir et remplacent donc ses valeurs par défaut. |
| `workspace_prefix` | non | Chemin de cycle de vie par session, enregistré pour le nettoyage sous la forme `<prefix>/<session-id>`. Il ne sélectionne ni ne déplace le projet Git. Vaut par défaut `.local/share/hel/workspaces`, relativement au répertoire personnel de connexion. |

Un environnement d'exécution `bare` sur la machine accepte aussi :

| Clé | Obligatoire | Remarques |
| --- | --- | --- |
| `permissions` | non | `guardian` (la valeur par défaut) conserve les approbations configurées du harness ; `yolo` s'exécute sans contrainte. |

Les approbations du gardien sont prises en charge par Codex, Claude Code, Grok Build, OpenCode
et Muse Code. Kimi ne les fournit pas.

```toml
[machines.builder]
kind = "ssh"
host = "builder"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

### Hôtes macOS, y compris les Mac EC2

Utilisez Docker ou Apple container pour les sessions en conteneur sur ces hôtes. Les environnements
d'exécution Podman exigent un hôte Linux.

Un environnement d'exécution SSH bare peut s'exécuter directement sur un Mac Intel ou Apple silicon. Le
contrôleur détecte le système d'exploitation et l'architecture distants et envoie
le worker issu de sa propre version. Les contrôleurs Linux peuvent gérer des workers Mac ;
les archives de version incluent les deux workers macOS, un par architecture, et chaque paquet npm
macOS inclut le worker de sa propre architecture.

Activez Session à distance sur le Mac et configurez un accès SSH par clé non interactif.
Installez un Git fonctionnel (y compris les Xcode Command Line Tools si vous utilisez le Git
d'Apple), curl et les outils dont votre projet a besoin. Les harness basés sur Node réutilisent
Node.js 22 ou plus récent avec npm et npx lorsque l'environnement de connexion les fournit ;
le repli npm de DSH a besoin de Node.js 24.9 ou plus récent. Sinon, le worker télécharge
et vérifie avec curl sa version épinglée de Node.js. Mjolnir vérifie l'environnement d'exécution via
le shell de connexion du compte : la configuration du PATH de Homebrew a donc sa place dans la
configuration de connexion de ce shell, comme `.zprofile` pour zsh. Le worker utilise l'environnement
de connexion du compte cible, puis applique les éventuelles surcharges d'environnement
du profil configurées. Les commandes Apple container s'exécutent via SSH non interactif avec le
`PATH` système du Mac issu de `/etc/paths` :
le `/usr/local/bin/container` du paquet officiel est donc trouvé sans aucune
configuration de shell.

```toml
[machines.mac]
kind = "ssh"
host = "my-mac"

[targets.mac]
kind = "bare"
machine = "mac"
permissions = "guardian"
```

Sélectionnez un projet Git existant sur le Mac au démarrage d'une session. Les espaces de travail
et les points de contrôle suivent le même cycle de vie SSH bare décrit ci-dessous. Fermer
une session n'éteint pas le Mac et n'arrête pas les autres sessions.

Pour les Mac EC2, provisionnez vous-même l'instance et le Dedicated Host, puis utilisez son
adresse SSH dans cette configuration. L'hôte persiste après la fermeture des sessions.
Cette configuration SSH n'alloue ni ne libère d'hôtes AWS, n'installe pas Xcode
et ne gère pas les identités de signature. Pour les hôtes Podman EC2 Linux, utilisez `mj ec2 create`.

Lorsque vous développez à partir des sources, fournissez un worker construit à partir de la même révision
des sources que le contrôleur. `MJ_WORKER_DIR` accepte
`mj-worker-aarch64-apple-darwin` ou `mj-worker-x86_64-apple-darwin` ; l'ancien
`mj-worker-universal-apple-darwin` combiné est toujours accepté comme solution de repli pour
les bundles antérieurs à la séparation par architecture. Construisez un worker propre à une architecture
sur n'importe quel hôte, dans la même copie de travail que le contrôleur, avec
`GOOS=darwin GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=<dir> go/scripts/build.sh`
(`GOARCH=amd64` pour un Mac Intel) ; copiez `<dir>/mj-worker` sous le nom
correspondant dans ce répertoire. Un contrôleur de version publiée et un worker d'une autre
révision ne peuvent pas être mélangés.

### Préparation d'un projet bare distant

L'assistant de nouvelle session demande un répertoire Git absolu existant sur l'hôte
SSH. Mjolnir valide ce chemin à distance ; il n'y clone pas de bundle
configuré.

**Créer une copie de travail isolée** est coché par défaut pour une copie de travail principale et décoché pour
un arbre de travail lié existant ; vous pouvez changer l'un ou l'autre choix dans le récapitulatif final.
Lorsque l'option est cochée, Mjolnir crée un clone indépendant dans
`<repository>/.mj/clones/<session-id>` sur la branche par défaut. Les modifications de la
copie de travail source y restent. Lorsqu'elle est décochée, la session utilise directement la copie de travail
sélectionnée.

Comme la session travaille dans une copie de travail qui appartient à l'hôte, elle reste
là : `mj move` et `mj resume` refusent une cible située sur une autre machine
(`this session's working tree lives on <host>; resume it there`). Changer
de profil sur place fonctionne. Pour continuer ailleurs, faites un push de la branche de la session
et démarrez une nouvelle session à partir de celle-ci.

`workspace_prefix` est indépendant de ce fonctionnement par projet. Il dérive un
chemin de cycle de vie appartenant à Mjolnir, enregistré avec la cible et supprimé
lors du démontage. Il ne contrôle ni le projet sélectionné, ni l'emplacement de l'arbre de travail
lié, ni les racines fixes du worker et des profils préparés. Un `~/` initial est
interprété relativement au répertoire personnel de connexion SSH ; gardez la valeur par défaut, sauf si vous avez besoin
d'un autre espace de noms de nettoyage.

Un environnement d'exécution Podman s'exécute toujours sans contrainte et n'accepte pas `permissions`.
Il accepte les mêmes clés de conteneur qu'un environnement d'exécution Podman local (`image` et, éventuellement,
`platform`, `cpus`, `memory`, `environment`, `pull_policy`,
`workspace_storage`) :

```toml
[targets.builder-podman]
kind = "podman"
machine = "builder"
```

## Vérifier une cible

`mj doctor` comprend une vérification dédiée par environnement d'exécution sur une machine SSH, et une
vérification `machine.<id>` pour une machine qui n'a aucun environnement d'exécution, indiquant ce que le sondage
a trouvé. Elle
sonde d'abord la connectivité avec `ssh -o BatchMode=yes <host> true`, et ses
messages d'échec incluent la commande exacte pour corriger les causes courantes
(`ssh-copy-id` pour l'authentification par clé, `ssh-keyscan` pour une clé d'hôte non approuvée). Pour
un environnement d'exécution Podman, elle exécute ensuite les mêmes sondes Podman que sur cette machine, via
SSH. Avec `--smoke`, Podman via SSH reçoit aussi un test jetable run/exec/remove ;
un environnement d'exécution bare n'a pas de test de fumée.

Vous pouvez aussi toujours vérifier à la main que l'hôte est joignable
avant de vous fier à une cible :

```console
ssh <host> true
```

Si cette commande réussit de manière non interactive, les invocations SSH propres à Mjolnir devraient réussir elles aussi.
