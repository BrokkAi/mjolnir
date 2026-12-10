---
title: Exécuter le démon via SSH
description: Utiliser un tableau de bord Windows natif ou un navigateur avec un démon Mjolnir sur un ordinateur Linux.
sourceHash: "728236586e95"
---

Le placement SSH vous permet d'exécuter le démon Mjolnir sur un ordinateur
Linux distinct et d'utiliser le tableau de bord du terminal sur votre poste de
travail, y compris `mj.exe` natif sous Windows. L'ordinateur Linux détient vos
sessions, vos workers, vos paramètres et les identifiants de vos harness. Votre
poste de travail se connecte à sa connexion de contrôle via SSH. Le navigateur
se connecte directement à la visionneuse web de l'ordinateur Linux.

## Connecter votre poste de travail

Installez Mjolnir sur les deux ordinateurs en suivant leurs propres [instructions d'installation](/fr/install/).
Le client et le démon doivent utiliser le même protocole ; des builds
différents peuvent se connecter lorsque leurs protocoles correspondent.

La première fois que vous exécutez `mj` sur un ordinateur qui n'a jamais
exécuté de démon, il demande où le démon doit s'exécuter. Choisissez la
deuxième réponse et saisissez une destination SSH (`user@host`, ou un Host de
votre configuration SSH). Mjolnir s'y connecte, y démarre son démon si
nécessaire, et n'enregistre la table `[daemon]` ci-dessous qu'une fois cette
connexion établie. S'il ne parvient pas à se connecter, il affiche l'erreur SSH
et pose de nouveau la question ; vous pouvez revenir en arrière et démarrer
plutôt un démon sur cet ordinateur. SSH doit déjà fonctionner sans demande de
mot de passe. Appuyez sur Ctrl-C pour annuler une tentative de connexion. Face
à une question, Ctrl-C ou Ctrl-D quitte sans choisir. Pour passer des options
telles que `-i` ou un port, définissez-les dans votre configuration SSH ou dans
`ssh_args` ci-dessous.

Pour définir le placement vous-même, ou pour le modifier plus tard, indiquez
ceci dans la configuration Mjolnir de votre poste de travail :

```toml
[daemon]
runtime = "ssh"
host = "linux-box"             # an SSH destination or ~/.ssh/config alias
instance = "remote-dev"        # optional; defaults to the client's instance (none: the remote's own)
ssh_args = []                  # for example ["-i", "C:/Users/me/.ssh/id_ed25519"]
remote_command = "mj"           # or the installed executable's absolute Linux path
```

Seule cette table de placement a sa place sur le poste de travail. Tous les
autres paramètres se trouvent sur la machine du démon ; utilisez le tableau de
bord pour modifier les paramètres du démon. Pour conserver une configuration
distincte pour le développement, choisissez la même instance nommée à chaque
appel :

```console
mj --instance remote-dev daemon status
mj --instance remote-dev
```

L'état indique l'hôte du démon configuré et l'instance distante, le fichier de
configuration du client, les deux builds et les deux versions du protocole. Il
indique `same_source: true` lorsque les builds correspondent. Si les protocoles
diffèrent, mettez à jour le côté le plus ancien par son propre canal
d'installation. Le client SSH n'installe ni ne remplace jamais le démon distant.

SSH doit fonctionner avec une authentification par clé et une clé d'hôte
approuvée avant que Mjolnir ne se connecte. Connectez-vous d'abord avec
`ssh linux-box` pour vérifier l'accès et la confiance envers l'hôte. Utilisez
votre configuration SSH ou `ssh_args` pour les options de connexion. Mjolnir
exécute `remote_command` via le shell de connexion de l'utilisateur distant :
le profil de ce shell doit donc placer le `mj` installé dans le PATH. Si ce
n'est pas le cas, utilisez un chemin absolu tel que `/home/me/.local/bin/mj`.
La configuration distante doit utiliser le placement sur l'hôte ou en
conteneur, plutôt que de renvoyer vers un autre démon SSH.

## Projets et paramètres

Les chemins de projet désignent des emplacements sur la machine du démon.
Indiquez un chemin Linux explicite lorsque vous démarrez une session depuis la
ligne de commande :

```console
mj --instance remote-dev go --path /home/me/Projects/my-project
```

Votre répertoire courant Windows n'est pas un chemin de projet Linux. Le
tableau de bord du terminal et le navigateur sont les interfaces clientes
distantes. Le tableau de bord utilise SSH pour contrôler le démon. Les
commandes de la CLI `mj` qui utilisent l'API HTTP se connectent directement à
la visionneuse : celle-ci doit donc être joignable depuis l'ordinateur client.

## Atteindre la visionneuse web

SSH transporte la connexion de contrôle, pas le trafic HTTP de la visionneuse
web. Ouvrez dans votre navigateur l'URL de la visionneuse annoncée par le
démon. Le poste de travail doit pouvoir joindre directement cette adresse.

Sur l'ordinateur Linux, utilisez une détection Tailscale fonctionnelle :

```toml
[phone]
tailscale_detect = true
```

Ou configurez une adresse joignable et TLS, avec les fichiers de certificat sur
Linux :

```toml
[phone]
bind = "192.168.1.50:8080"
tls_cert = "/home/me/certs/viewer.crt"
tls_key = "/home/me/certs/viewer.key"
```

Consultez [Visionneuse web](/fr/web-viewer/) pour la configuration. Une adresse
de bouclage annoncée telle que `127.0.0.1`, ou une adresse générique telle que
`0.0.0.0`, produit une erreur qui vous demande de configurer l'adresse de la
visionneuse du démon. Les connexions de contrôle peuvent fonctionner alors que
la visionneuse reste injoignable. Un démon distant en conteneur ne publie pas
sa visionneuse pour ce mode.

## Connexions, import, voix et images

**Paramètres → Connexion** démarre la connexion du harness sur la machine du
démon et affiche son terminal dans un volet du tableau de bord. Appuyez sur
**Ctrl+]** pour fermer le volet. Les rappels OAuth du navigateur vers
`localhost` sur l'ordinateur Linux peuvent ne pas aboutir depuis votre poste
de travail. Les méthodes par code à coller et par clé d'API évitent ce rappel ;
les méthodes disponibles dépendent du harness. Lorsque la machine du démon n'a
pas d'environnement de bureau, la connexion ChatGPT de Codex utilise un code
d'appareil : le volet affiche une adresse web et un code, et vous terminez la
connexion depuis un navigateur sur n'importe quel ordinateur.

**Importer** lit l'historique de votre harness sur l'ordinateur client et
l'envoie au démon. Choisissez le chemin du projet sur la machine du démon dans
la boîte de dialogue d'import, ou passez `--path` à `mj import`. Vous pouvez
annuler pendant l'envoi de l'historique. Une fois que le démon a commencé à
enregistrer l'import, l'annulation n'est plus possible. La visionneuse web ne
propose pas l'import.

La **voix** est enregistrée sur le client et envoyée au démon pour être
transcrite avec les identifiants du démon. Le **collage d'image** envoie
l'image au démon lorsque vous la collez dans un message.

Le travail du tableau de bord qui lit l'état de la machine s'exécute lui aussi
sur le démon. Cela comprend la complétion des chemins, la découverte des
projets et des paramètres, les tests des cibles et l'installation du cache de
compilation `mbx`. Le tableau de bord n'a pas besoin de ces chemins ni de ces
outils sur l'ordinateur client.

## Builds de développement

Pour essayer un client Windows compilé depuis les sources avec un démon compilé
depuis le même commit, compilez les deux dans la copie de travail de
l'ordinateur Linux. `mj` est en Go pur : Linux compile donc aussi le client
Windows, et Windows n'a besoin d'aucun outil de compilation :

```bash
scripts/install.sh
GOOS=windows GOARCH=amd64 MJ_GO_OPTIMIZE=1 MJ_GO_PACKAGES=./cmd/mj \
  MJ_GO_OUTPUT="$PWD/go/bin/windows" go/scripts/build.sh
```

La première commande installe le build Linux (consultez `CONTRIBUTING.md`). La
seconde écrit `go/bin/windows/mj.exe`. Copiez ce fichier sur l'ordinateur
Windows, par-dessus le `mj.exe` d'une installation existante
(`%LOCALAPPDATA%\Programs\Mjolnir\bin` par défaut) ou dans n'importe quel
répertoire du PATH, configurez le placement SSH de l'instance choisie, puis
exécutez `mj --instance remote-dev daemon status` : la commande indique l'hôte
configuré et les deux builds, et signale `same_source: true` lorsqu'ils
correspondent.
