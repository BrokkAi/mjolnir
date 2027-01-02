---
title: Images de conteneur personnalisées
description: Ce qu'une image de conteneur doit fournir pour fonctionner avec n'importe quel environnement d'exécution de conteneurs local ou SSH.
sourceHash: "cef989d3a600"
---

Par défaut, Mjolnir utilise `ghcr.io/brokkai/mjolnir/session-base:latest` pour les sessions
en conteneur. Cette image est l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04,
avec Node.js et les harness d'agent épinglés préinstallés. Utilisez
`mj image build` pour construire une image propre à un bundle à partir de la
recette mise du dépôt, ou définissez l'`image` d'une cible sur une image personnalisée qui
respecte le contrat ci-dessous. Le [mode démon en conteneur](/fr/daemon-container/) a
sa propre image et sa propre configuration.

## Le point d'entrée

mj démarre le conteneur d'une session en mode détaché, avec `sh -c 'trap "" ...; exec sleep infinity'`
comme commande (le trap fait que les signaux envoyés au processus principal du conteneur n'ont aucun effet), et exécute chaque commande ultérieure — le téléversement du worker, Git, le harness
et le pont ACP — avec `exec` dans ce conteneur en cours d'exécution. Votre image
a besoin d'un shell POSIX et d'un binaire `sleep` dans `PATH`. Elle n'a besoin d'aucun
superviseur de processus ni système d'init particulier au-delà de cela.

## Git et GitHub CLI

Si `git` ou `gh` est absent, Mjolnir installe lui-même les deux la première fois qu'une
session en a besoin, avec celui des gestionnaires `apt-get`, `dnf`, `yum` ou `apk` qu'il
trouve, et configure `gh auth git-credential` comme assistant d'identifiants HTTPS
pour `github.com` et `gist.github.com`. Cette installation automatique nécessite root ou
`sudo` sans mot de passe dans le conteneur, ainsi que l'un de ces gestionnaires de paquets.

Si votre image s'exécute sous un utilisateur non root sans `sudo`, ou utilise un autre
gestionnaire de paquets, intégrez vous-même `git` et `gh` à l'image. Dans les deux cas,
c'est `gh` qui permet aux push Git en HTTPS de fonctionner avec le jeton GitHub que Mjolnir synchronise dans
la session (consultez [Cibles en conteneur](/fr/containers/)).

Mjolnir transmet au harness ses paramètres Git au moyen d'un fichier de configuration
détenu par le worker et désigné par `GIT_CONFIG_GLOBAL`. Ce fichier inclut d'abord la
configuration globale propre à l'utilisateur de la session, de sorte que les paramètres de l'image et de l'utilisateur s'appliquent toujours, puis
fait pointer les assistants d'identifiants de `github.com` et `gist.github.com` vers
l'enveloppe `gh` du worker. Un fichier est utilisé parce que certains harness retirent
les noms de variables qui ressemblent à des identifiants des processus qu'ils démarrent, ce qui
ne transmettrait qu'une partie d'un paramètre équivalent par variables d'environnement.

## Ponts ACP

Pour chaque harness, Mjolnir cherche d'abord dans `PATH` un binaire de pont intégré à l'image :
`codex-acp`, `claude-agent-acp`, `kimi`, `grok`, `opencode` ou `dsh-acp`. S'il n'en trouve
pas, le worker installe l'artefact épinglé exact de Mjolnir dans un cache qu'il réserve par un bail.
Codex, Claude Code et DSH utilisent `npm ci` ; les autres harness utilisent leurs artefacts
directs ou des paquets épinglés. Mjolnir réutilise un Node.js et un npm compatibles présents dans
l'image, ou télécharge et vérifie son Node.js épinglé dans le cache de l'utilisateur avec
son propre client HTTPS. DSH nécessite Node.js 24.9 ou une version plus récente ; lorsque l'image n'a pas
d'environnement d'exécution compatible, Mjolnir fournit un Node.js 24.24.0 géré. L'installation
des harness ne nécessite ni `curl`, ni `tar`, ni un programme d'installation d'éditeur basé sur le shell.
Codex utilise aussi l'installation épinglée lorsque la version du pont dans l'image diffère
de l'épinglage de Mjolnir. Le choix et l'installation se terminent avant que le worker ne démarre
une session ACP.

Les versions épinglées de Node.js pour Linux sont des builds glibc. Une image musl doit fournir
son propre environnement d'exécution Node.js 22+ compatible ou un pont intégré à l'image ; Mjolnir
signale l'absence du chargeur glibc avant de télécharger une archive inutilisable.

Un `opencode` intégré à l'image doit être OpenCode 2, car chaque session importe ses
connexions avec `opencode auth import` avant de démarrer.

L'image de session par défaut de Mjolnir intègre `@brokkai/dsh-acp@0.8.4`. Sur une image
personnalisée, Mjolnir réutilise un `dsh-acp` compatible présent dans `PATH` lorsqu'il est disponible ;
sinon, il installe le paquet npm épinglé dans son cache de harness géré.
Le paquet contient les binaires de la version et l'environnement d'exécution DSH épinglé, et nécessite
Node.js 24.9 ou une version plus récente. Mjolnir fournit un Node.js 24.24.0 géré lorsque l'image
n'a pas d'environnement d'exécution compatible. Linux nécessite glibc 2.34 ou une version plus récente : les images musl
comme Alpine ne peuvent donc pas exécuter DSH.

Intégrer les ponts à une image personnalisée évite ce coût d'installation.
Les images Codex doivent installer la version du pont épinglée par
Mjolnir et définir `CODEX_PATH` sur l'exécutable Codex installé afin que le pont
exécute le fournisseur choisi.

Les commandes de worker et de pont détenues par Mjolnir sont démarrées avec l'environnement que le
worker a découvert, et non sous un shell de connexion qui leur serait propre. Les images doivent donc
exposer les outils requis dans le `PATH` ordinaire de leurs processus ; une configuration de PATH qui n'existe
que dans un fichier de configuration de l'utilisateur n'est visible que si le shell propre à l'utilisateur de l'image la lit
pendant la sonde de démarrage du worker. L'interface `!command` documentée exécute toujours
la commande via `bash -lc` : une image personnalisée doit donc aussi fournir `bash` dans
`PATH` pour que cette interface fonctionne. Ces commandes utilisent volontairement l'environnement
de shell de l'utilisateur de la session.

Mjolnir peut installer Muse Code et son adaptateur ACP à la demande. Pour les intégrer
à une image personnalisée, placez `muse-acp` dans `PATH` et définissez `MUSE_CLI` sur le
chemin absolu de l'exécutable `muse` natif. Le fichier
`go/internal/harnessinstall/assets/muse/runtime.json` du programme d'installation géré liste la version épinglée
du binaire natif et ses sommes de contrôle par plateforme.

## Outils du projet

Après le clonage, le worker installe aussi dans votre image la recette mise de chaque dépôt (consultez
[Environnements de projet](/fr/project-environments/)). Il utilise un
`mise` présent dans le `PATH` de l'image s'il y en a un ; sinon, il télécharge le mise
statique épinglé de Mjolnir, qui fonctionne aussi bien sur les images glibc que musl. Les images qui
définissent `MISE_DATA_DIR`, `RUSTUP_HOME` ou `CARGO_HOME` conservent leurs valeurs : les outils
que vous avez préinstallés avec mise sont donc réutilisés. Les dépôts sans recette laissent
l'environnement de votre image intact. `[bootstrap.packages]` nécessite root ou
`sudo` sans mot de passe et un gestionnaire de paquets pris en charge par mise.

Vous pouvez aussi épingler des outils dans une configuration mise globale. Une session utilise
le répertoire `mise` sous le `XDG_CONFIG_HOME` du compte de connexion, ou
`~/.config/mise` s'il n'est pas défini (`/root/.config/mise` dans une session Podman).
Chaque harness et chaque commande qu'il exécute reçoivent ce répertoire comme `MISE_CONFIG_DIR`,
même lorsqu'un harness dispose de son propre `XDG_CONFIG_HOME` préparé. Pour choisir une autre
configuration, définissez `MISE_CONFIG_DIR` ou `MISE_GLOBAL_CONFIG_FILE` dans l'image ou dans
l'environnement de la cible.

Si `MISE_DATA_DIR` n'est pas défini, les outils qu'une session trouve ou installe avec mise
se trouvent dans `/opt/mise` lorsqu'un dépôt a une recette et, sinon, dans le répertoire mise
propre au compte de connexion, normalement `~/.local/share/mise`. C'est identique pour tous
les harness. Au démarrage d'un conteneur, Mjolnir crée `/opt/mise`, appartenant à
l'utilisateur configuré du conteneur, s'il n'existe pas. Un `/opt/mise` existant est laissé
tel quel.

Mjolnir démarre ses propres ponts basés sur Node avec le Node qu'il a résolu pour eux,
et non avec le premier `node` trouvé dans `PATH` : un projet qui épingle un Node plus ancien
n'affecte donc pas le harness.

## Espace de travail et fichiers propres à Mjolnir

Les sessions travaillent sous `/workspace`. Par ailleurs, Mjolnir écrit son propre binaire
de relais de session et une copie préparée, filtrée par liste d'autorisation, du profil du harness
(identifiants, configuration, skills et éléments similaires) sous `/var/lib/hel/` dans le
conteneur — par exemple `/var/lib/hel/workers/<session-id>` et
`/var/lib/hel/profiles/<session-id>`.

Les nouveaux conteneurs de session Podman s'exécutent avec l'uid et le gid `0:0` dans l'espace de noms
utilisateur sans root par défaut. L'uid 0 du conteneur correspond au compte de l'hôte qui exécute Mjolnir.
Par défaut, le conteneur utilise le répertoire personnel du compte root, `/root`, sauf si
l'image ou l'environnement de la cible en définit un autre. Les profils de harness
restent préparés sous `/var/lib/hel/profiles/<session>`. Les workers et profils téléversés
appartiennent à l'utilisateur configuré du conteneur avant que leurs permissions
ne soient restreintes. Docker et Apple container conservent l'utilisateur et le `HOME` de l'image. Sur
ces moteurs, cet utilisateur a besoin d'un accès en écriture à `/workspace` et à `/var/lib/hel`.

Les images ont besoin de `chown` et de `stat -c '%u:%g'` (GNU coreutils et BusyBox les
fournissent tous deux). L'image de référence crée `/workspace` et `/var/lib/hel`
avant de passer à son utilisateur `hel` ; la correspondance de l'uid 0 de Podman sans root rend ces
répertoires accessibles en écriture aux sessions Podman sans changer les propriétaires
des couches de l'image.

## Tests de navigateur et outils de profilage

Rien dans le contrat des conteneurs n'exige l'un ou l'autre, mais l'image de référence intègre
les deux pour qu'ils soient toujours disponibles. Cela évite de dépendre de l'installation de paquets
à l'exécution, qui peut être impossible avec l'utilisateur d'image configuré de Docker ou d'Apple container.

Le Chromium de Playwright a besoin d'un ensemble de bibliothèques partagées X11, GTK et de polices que
la plupart des images de base omettent. L'image de référence les installe avec
`npx playwright@<version> install-deps chromium`, épinglé à la même version de Playwright
que celle qu'utilise `tests/e2e/web/package.json`, et préinstalle le shell sans interface de Chromium
dans `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright` afin qu'une exécution des tests
n'ait pas besoin du réseau. Seul le shell est intégré, et c'est ce que lance une configuration
`headless: true` ; ajoutez vous-même `npx playwright install chromium` si vous avez besoin
de Chromium avec interface. Si votre image omet tout cela, exécutez
`npx playwright install --with-deps chromium` dans la session avant les tests de navigateur,
ce qui nécessite root ou `sudo` sans mot de passe.

Pour une analyse locale facultative de la couverture, l'image de référence contient le
composant rustup `llvm-tools-preview`, `cargo-llvm-cov` épinglé et `lcov`, afin que
`genhtml` puisse produire le rendu de la sortie lcov.

L'image de référence contient aussi `perf` (le `linux-perf` de Debian),
`cargo-flamegraph`, `samply` et `heaptrack`. `perf` dépend du
noyau de l'hôte et de la politique de l'environnement d'exécution autant que de l'image : il nécessite
que `kernel.perf_event_paranoid` vaille 1 ou moins sur l'hôte, ou un environnement
qui fournit déjà la capacité requise. Mjolnir n'a aucune clé de configuration
pour ajouter des capacités au conteneur ou des arguments arbitraires à l'environnement d'exécution.

## Métriques de ressources

mj échantillonne `/sys/fs/cgroup` (`memory.current`, `memory.max`,
`memory.swap.current`, `memory.swap.max`, `cpu.stat`, `cpu.max`) dans le
conteneur pour alimenter les valeurs de CPU et de mémoire du volet des ressources. Cela
nécessite cgroup v2. Si ces fichiers ne sont pas lisibles, la commande d'échantillonnage
échoue, et Mjolnir écarte silencieusement cet échantillon manqué au lieu de signaler une
erreur — la session continue de s'exécuter normalement, mais le volet des ressources n'affichera pas
ses valeurs actuelles. Rien dans l'exécution du conteneur ou de la session
elle-même ne dépend de la présence de cgroup v2.

## Ce que vous ne pouvez pas remplacer

La configuration des modèles de conteneur expose exactement sept clés : `image`,
`platform`, `cpus`, `memory`, `environment`, `pull_policy` et
`workspace_storage`. La politique de téléchargement s'applique aux cibles Podman, Docker et Apple container.
Toutes trois participent aux téléchargements d'images en arrière-plan et aux actualisations admissibles
des tags mobiles, y compris pour les cibles Podman et Docker via SSH ; le lancement
évalue aussi la politique configurée. Un stockage d'espace de travail autre que celui par défaut
est réservé à Podman ; les cibles Docker et Apple le refusent.
Il n'existe aucune clé de configuration
pour des arguments supplémentaires arbitraires de l'environnement d'exécution des conteneurs. Mjolnir déduit
lui-même le reste de la commande d'exécution — le nom de conteneur généré et les
étiquettes de propriété `dev.mj.session`, `dev.mj.managed` et `dev.mj.instance` qu'il utilise
pour retrouver et récupérer plus tard ses propres conteneurs — et vérifie que rien ne peut remplacer
ces éléments avant de démarrer un conteneur.

## Exemple de cible

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
# Selects the image platform and the matching mj worker architecture.
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.podman.environment]
# Extra container environment variables, merged in at container start.
RUSTFLAGS = "-D warnings"
```

Utilisez `kind = "docker"` sous une table `[targets.docker]` pour appliquer le même contrat
d'image sur Docker.
