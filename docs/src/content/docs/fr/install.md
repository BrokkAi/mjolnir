---
title: Installer Mjolnir
description: Installer le contrôleur Mjolnir 2 et ses workers fournis sous Linux, macOS, WSL2 ou Windows natif.
sourceHash: "e0ded980c920"
---

Le contrôleur de Mjolnir s'exécute sous Linux et macOS. Sous Windows, utilisez une distribution Linux sous WSL2 ; un build Windows natif est aussi publié en préversion (consultez [Windows natif](#windows-natif-préversion)).

Le programme d'installation des versions publiées est la voie la plus simple. Le paquet npm et la formule Homebrew installent le même bundle de version. Mjolnir est écrit en Go, et une version publiée en est un build pour chaque plateforme ; pour travailler sur Mjolnir lui-même, consultez [Compiler depuis les sources](#compiler-depuis-les-sources). Si votre `mj` est en version 3.1.0 ou antérieure, consultez [Passer d'une version Rust](#passer-dune-version-rust).

## Programme d'installation des versions publiées

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash
```

Le programme d'installation choisit la version publiée correspondant à l'architecture Linux ou macOS courante, vérifie les artefacts téléchargés à l'aide des fichiers de somme de contrôle publiés à côté d'eux (une version qui n'en a pas est refusée) et les installe par défaut dans `~/.local/bin`. Un bundle de version contient :

- `mj`, le contrôleur du terminal et la CLI
- `mj-voice-worker`, utilisé pour la dictée locale
- des workers de session Linux statiques x86_64 et ARM64 pour les cibles distantes et en conteneur
- sous macOS, un `mj-worker` natif pour les sessions bare locales

Sous Linux, `mj` et `mj-voice-worker` chargent la glibc du système au moyen du
chargeur GNU standard ; seuls les workers de session sont des binaires statiques. Alpine et
les autres distributions musl ne sont pas des cibles des versions publiées du contrôleur.

Installez Git 2.39.5 ou une version plus récente sur le contrôleur. Mjolnir utilise Git sur l'hôte
et sur les cibles SSH ; `mj doctor` vérifie la version locale de Git et les cibles SSH bare
configurées. Les versions plus anciennes ne peuvent pas relire le travail fusionné avant le push.

Si `~/.local/bin` n'est pas déjà dans `PATH`, le programme d'installation propose de mettre à jour le profil de shell détecté. Ouvrez un nouveau shell avant d'exécuter `mj`, ou ajoutez vous-même le répertoire à `PATH`. La dernière ligne du programme d'installation vous indique d'exécuter `mj` ; consultez [Premier lancement](#premier-lancement).

Épinglez une version ou choisissez une autre destination avec des variables d'environnement :

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_VERSION=vX.Y.Z bash
```

Remplacez `vX.Y.Z` par l'étiquette de la version que vous voulez installer.

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_INSTALL_DIR="$HOME/bin" bash
```

`MJOLNIR_INSTALL_DIR` a priorité sur la variable compatible `INSTALL_DIR`. Le script accepte aussi `MJOLNIR_GITHUB_OWNER` pour un autre propriétaire des versions publiées, `GITHUB_TOKEN` pour des requêtes authentifiées à l'API GitHub, et `PROFILE` pour choisir le profil de shell qu'il peut mettre à jour.

Relancez le programme d'installation pour mettre à jour ou réparer une installation. Son cache de sommes de contrôle évite de télécharger de nouveau une archive inchangée.

## Passer d'une version Rust

Les versions jusqu'à v3.1.0 étaient compilées à partir du code source Rust d'origine de Mjolnir. Chaque version ultérieure est le build Go : le même `mj`, le même démon et les mêmes workers, qui lisent la même configuration et les mêmes données, publiés sous les mêmes noms d'archive et de paquet pour Linux, macOS et Windows.

Un `mj` Rust installé ne demande aucune intervention. Sa vérification de mise à jour habituelle (consultez [Maintenir Mjolnir à jour](#maintenir-mjolnir-à-jour)) trouve la version suivante et demande `Upgrade now? [Y/n]` comme pour toute autre version ; répondre `y` installe le build Go à sa place et redémarre dessus. Cela vaut aussi bien pour les installations par le programme d'installation des versions publiées que par npm et Homebrew. Le nouveau `mj` remplace le démon en cours d'exécution, les sessions continuent de s'exécuter, et le worker de chaque session passe au nouveau build dès que la session est inactive.

**Ce passage est sans retour.** Le build Go met à niveau le stockage lorsque son démon l'ouvre pour la première fois, et un `mj` Rust ne peut plus ouvrir ce stockage ensuite. Celui qui le rencontre, qu'il soit resté ouvert dans un autre terminal ou réinstallé par-dessus, le refuse (`Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188`) et s'arrête ; le démon Go et ses sessions continuent de s'exécuter. Sauvegardez le répertoire de données avant la mise à niveau si vous pensez vouloir revenir à une version Rust.

Deux éléments qui existaient pour le build Rust ont disparu :

- **Cargo n'est plus un canal d'installation.** Aucune nouvelle version n'est publiée sur crates.io : un `mj` installé avec Cargo reste donc à sa dernière version et ne se voit jamais proposer de mise à jour. Installez plutôt avec le programme d'installation des versions publiées, npm ou Homebrew, et supprimez les anciens `mj`, `mj-worker` et `mj-voice-worker` du répertoire des binaires de Cargo (normalement `~/.cargo/bin`) afin qu'ils ne masquent pas les nouveaux dans `PATH`.
- **Il n'y a plus de choix de build.** La v3.1.0 proposait le build Go pour Linux à côté du build Rust, au choix avec **Paramètres → Avancé → Implémentation** (`advanced.implementation` dans `config.toml`) ou avec `MJOLNIR_IMPLEMENTATION=go` pour le programme d'installation. Les deux ont disparu : le paramètre n'apparaît plus, et une valeur laissée dans `config.toml` ou sur la ligne de commande du programme d'installation est ignorée. Une installation Go de la v3.1.0 se met à niveau comme n'importe quelle autre.

En mode démon en conteneur (`daemon.runtime = "podman"` ou `"docker"`), le démon exécute l'image de conteneur de la version, qui est le build Go de la même version que le `mj` qui le démarre.

## Windows natif (préversion)

Chaque version publie aussi `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`,
avec `mj.exe`, `mj-voice-worker.exe` et les mêmes workers de session Linux statiques
x86_64 et ARM64. Le build x64 fonctionne aussi sous Windows sur ARM grâce à l'émulation.
Installez-le depuis PowerShell :

```powershell
irm https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.ps1 | iex
```

Le programme d'installation exige le fichier SHA-256 associé à la version et installe dans
`%LOCALAPPDATA%\Programs\Mjolnir\bin` pour l'utilisateur courant, en ajoutant ce répertoire au
`Path` de l'utilisateur sauf si `MJOLNIR_NO_MODIFY_PATH` est défini. `MJOLNIR_INSTALL_DIR` et
`MJOLNIR_VERSION` fonctionnent comme pour `install.sh`. Le relancer remplace les
fichiers installés, y compris un `mj.exe` en cours d'exécution.

Le bundle de préversion ne contient que des workers de session Linux : les sessions s'exécutent donc sur
des cibles en conteneur ou SSH. Les sessions bare locales ne sont pas disponibles. La cible
`podman` intégrée fonctionne avec une machine Podman, par exemple depuis Podman Desktop ;
consultez [Windows natif](/fr/podman/#windows-natif). La cible `docker` intégrée fonctionne
avec le moteur Linux de Docker Desktop ; consultez
[Windows natif](/fr/docker/#windows-natif).

## Homebrew

```sh
brew tap brokkai/tap
brew trust brokkai/tap
brew install --formula brokkai/tap/mjolnir
```

Indiquez le nom complet de la formule. Un simple `brew install mjolnir` installe à la place de `mj` un cask Homebrew sans rapport et obsolète qui porte le même nom. Les versions récentes de Homebrew refusent de charger les formules d'un tap tant que vous ne lui faites pas confiance ; c'est ce que fait `brew trust`. La formule installe le même bundle de version dans le `libexec` de Homebrew et ne place que `mj` dans `PATH`.

## Maintenir Mjolnir à jour

À chaque démarrage interactif, avant de démarrer le démon, `mj` demande au canal par lequel il a été installé s'il existe une version plus récente. Si c'est le cas, mj indique ce qu'il a trouvé et demande `Upgrade now? [Y/n]` avant de modifier quoi que ce soit. Répondre `y` lance la mise à niveau propre à votre méthode d'installation et redémarre mj dans la nouvelle version :

- Les installations par le programme d'installation des versions publiées sous Linux, macOS et Windows téléchargent l'archive de la version, vérifient son fichier SHA-256 associé, mettent à jour la CLI et les binaires auxiliaires fournis, puis redémarrent mj.
- Installations npm : mj exécute `npm install -g @brokkai/mjolnir@latest` afin que npm reste propriétaire de `node_modules`. Les exécutions par `npx` sont éphémères : mj se contente donc d'afficher la commande.
- Installations Homebrew : mj exécute `brew update` (pour que l'index local des formules apprenne l'existence de la version) puis `brew upgrade --formula brokkai/tap/mjolnir` (le nom seul `mjolnir` désigne un cask Homebrew sans rapport).

Un `mj` issu d'une version Rust (v3.1.0 ou antérieure) atteint le build Go par cette même vérification ; consultez [Passer d'une version Rust](#passer-dune-version-rust). Une version plus récente à laquelle manque l'archive de votre plateforme est signalée comme un échec de la vérification de mise à jour, et `mj` démarre tel quel.

Lorsque `mj` trouve le démon en train d'exécuter un autre build, il ne remplace le démon que si son propre build est plus récent : une version ultérieure ou, au sein d'une même version, un build d'un commit ultérieur, ou, pour un même commit, celui dont l'exécutable a été installé en dernier. Un `mj` plus ancien, comme une copie périmée placée plus tôt dans `PATH`, utilise le démon plus récent et le signale. Lorsque `mj` ne peut pas déterminer quel build est le plus récent, il conserve aussi le démon en cours d'exécution et le signale ; `mj daemon restart` le remplace alors.

La vérification contacte l'endpoint propre au canal — GitHub Releases, le registre npm ou le tap Homebrew sur GitHub — et elle est entièrement ignorée pour les commandes non interactives, les builds de développement, ou lorsque `MJOLNIR_NO_UPDATE_CHECK` est défini. Définissez cette variable pour désactiver complètement les vérifications automatiques de mise à jour.

`mj update` effectue la même mise à niveau sans poser de question, pour un script ou un autre programme : il installe la version plus récente correspondant à votre méthode d'installation, puis se termine, sans rien redémarrer. La prochaine commande `mj` qui se connecte remplace le démon en cours d'exécution. Lors d'une exécution par `npx`, il affiche la commande à lancer, et sur un build de développement, il ne change rien. `mj update --json` affiche un seul objet JSON au lieu d'une phrase : `outcome` (`up_to_date`, `updated`, `manual` ou `development_build`), `current` et, lorsqu'une version plus récente existe, `latest` et, pour `manual`, la `command`. L'[application de bureau](/fr/desktop/) l'exécute toutes les heures : un `mj` qui n'est utilisé que par l'application reste donc à jour. Comme vous le demandez explicitement, `mj update` s'exécute même lorsque `MJOLNIR_NO_UPDATE_CHECK` est défini.

## npm ou npx

Le paquet npm nécessite Node.js 18 ou une version plus récente et prend en charge macOS et Linux basé sur glibc, en x86_64 et ARM64. Un environnement Linux sous WSL2 est pris en charge lorsqu'il remplit ces conditions.

Installez-le globalement :

```sh
npm install -g @brokkai/mjolnir
```

Ou exécutez-le sans installation globale :

```sh
npx -y @brokkai/mjolnir
```

Le paquet contient le bundle natif de la plateforme choisie ; il ne télécharge pas de binaire au premier lancement. Windows natif n'est pas une cible npm.

## Compiler depuis les sources

Mjolnir est écrit en Go. Le compiler nécessite Git, Python 3 et Go ; `go/go.mod` indique la version de Go, et un Go plus ancien télécharge lui-même cette chaîne d'outils. Clonez le dépôt et compilez `mj` et le worker de session pour cette machine :

```sh
git clone https://github.com/BrokkAi/mjolnir.git
cd mjolnir
go/scripts/build.sh
go/bin/mj --version
```

Utilisez le script plutôt qu'un simple `go build` : il inscrit l'identité du build dans les deux programmes, et `mj` refuse un worker qui ne porte pas cette marque. Le résultat dans `go/bin` est un build de développement. Il refuse de démarrer, remplacer, arrêter ou migrer le démon et le stockage de votre Mjolnir installé : donnez-lui donc une instance qui lui est propre :

```sh
go/bin/mj --instance dev
```

`go/bin/mj-worker` exécute les sessions bare locales. Les cibles en conteneur et distantes ont besoin, à côté de `mj`, d'un worker Linux pour l'architecture de la cible, nommé `mj-worker-<target-triple>`. Le module Go est écrit en Go pur : il se compile donc de façon croisée depuis n'importe quel hôte :

```sh
GOOS=linux GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=go/bin/linux-arm64 go/scripts/build.sh
cp go/bin/linux-arm64/mj-worker go/bin/mj-worker-aarch64-unknown-linux-musl
```

Pour les cibles x86_64, utilisez `GOARCH=amd64` et le nom `mj-worker-x86_64-unknown-linux-musl`. La [référence de configuration](/fr/configuration/#surcharges-de-processus-et-de-chemins) décrit les remplacements du chemin du worker et des téléchargements vérifiés.

L'auxiliaire de dictée est un module séparé et le seul élément qui nécessite un compilateur C :

```sh
go -C go/voice-worker build -o ../bin/mj-voice-worker .
```

Il charge la bibliothèque audio du système à l'exécution : aucun en-tête de développement audio n'est donc nécessaire pour le compiler.

Les archives des versions publiées sont produites par `go/scripts/package-release.sh`, qui empaquette les programmes ci-dessus pour le système d'exploitation sur lequel il s'exécute.

## Vérifier l'installation

```sh
mj --version
mj doctor
```

`mj doctor` vérifie le contrôleur, la configuration, les identifiants des harness, les cibles et les workers requis. Résolvez les erreurs signalées avant de lancer une session ; le [guide de dépannage](/fr/troubleshooting/) explique les échecs courants.

## Premier lancement

Mjolnir exécute un agent de code et peut installer sa propre copie épinglée lorsque vous vous
connectez. Choisissez **Configurer un agent géré** sur l'écran d'accueil ou dans Paramètres →
Profils d'agent ; Mjolnir crée le profil et ouvre la connexion. Si vous avez déjà
un agent installé et connecté, **Détecter les profils** le trouve. DSH et
MiniMax Code ne nécessitent aucune connexion dans Mjolnir : chacun a donc besoin de sa clé d'API,
soit `DEEPSEEK_API_KEY`, soit `MINIMAX_API_KEY`. Exportez-la avant de démarrer `mj`, ou laissez-la
non définie : la configuration gérée vous demande alors la clé et l'enregistre dans `secrets.toml`,
à côté de `config.toml`. Allez ensuite dans un répertoire de projet et exécutez `mj` :

```sh
cd path/to/your/repository
mj
```

Le premier `mj` interactif découvre automatiquement les agents installés, les clés d'API exportées vers lui qui ne demandent pas de connexion et le dépôt GitHub courant, et chaque lancement ultérieur d'un simple `mj` ajoute des profils pour les agents nouvellement installés ; `mj go`, `mj workspaces` et le relancement après une mise à niveau ne le font pas. Un bref accueil signale les erreurs de prérequis, et les images de conteneur se téléchargent en arrière-plan. Utilisez **Détecter les profils** dans les Paramètres pour relancer la découverte des agents. `mj go` est un raccourci pour plus tard : il retient la configuration de chaque dossier et revient à la dernière conversation de ce dossier. Le [démarrage rapide](/fr/quickstart/) vous guide pas à pas dans la première session. Pour une configuration sans surveillance ou avancée, consultez [la configuration](/fr/configuration/), [les profils](/fr/profiles/), [les cibles](/fr/targets/) et la [référence complète de la CLI](/fr/cli-reference/).

## Désinstaller

Arrêtez d'abord vos sessions et le démon ; `mj daemon stop` seul laisse les workers de session en cours d'exécution. Le [démarrage rapide](/fr/quickstart/#arrêter-et-désinstaller) liste ce que chaque façon d'arrêter laisse en cours d'exécution et les fichiers et répertoires à supprimer.
