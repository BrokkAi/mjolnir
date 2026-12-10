---
title: Cibles Apple container
description: Installer et vérifier l'environnement d'exécution de conteneurs d'Apple pour des sessions Mjolnir jetables sur Apple silicon.
sourceHash: "8dc266986b9e"
---

Un environnement d'exécution `apple-container` exécute chaque session dans un
conteneur Linux distinct via la CLI `container` d'Apple. Il n'est disponible que
sur Apple silicon avec macOS 26 ou une version plus récente et, comme toute
cible isolée, il exécute le harness choisi dans son mode sans restriction.

## Installer l'environnement d'exécution

Installez le paquet signé officiel d'Apple en suivant les
[instructions d'installation du projet container](https://github.com/apple/container#initial-install).
Mjolnir ne le télécharge pas et ne l'installe pas à votre place.

Mjolnir démarre le service lorsqu'une session en a besoin. S'il trouve un
service arrêté, il exécute `container system start --enable-kernel-install`, qui
installe le noyau par défaut si nécessaire. Le démon Mjolnir démarre aussi le
service local en arrière-plan à son démarrage lorsqu'une cible Apple container
locale est configurée.

Sur un Mac Intel ou une version plus ancienne de macOS, utilisez plutôt une
[cible SSH distante](/fr/ssh/) ou une [cible EC2](/fr/aws/).

## Configurer une cible

Mjolnir fournit automatiquement cette cible locale sous macOS et vérifie
l'environnement d'exécution avant d'en autoriser le choix. Personnalisez-la dans
**prefix+s Paramètres → Environnements d'exécution** :

```toml
[targets.apple-container]
kind = "apple-container"
```

La cible accepte les champs communs des conteneurs :

| Clé | Obligatoire | Signification |
| --- | --- | --- |
| `image` | non | Image Linux utilisée pour chaque nouvelle session ; par défaut `ghcr.io/brokkai/mjolnir/session-base:latest`, l'image de session par défaut de Mjolnir, basée sur Ubuntu 24.04, avec Node.js et les harness d'agent épinglés préinstallés. |
| `pull_policy` | non | `auto` (par défaut), `always`, `newer`, `missing` ou `never`. |
| `platform` | non | Plateforme d'image explicite lorsque le choix de l'environnement d'exécution en a besoin. |
| `cpus` | non | Valeur de CPU de repli du backend lorsqu'un lancement par l'API omet une allocation par session. |
| `memory` | non | Valeur de mémoire de repli du backend lorsqu'un lancement par l'API omet une allocation par session. |
| `environment` | non | Variables d'environnement ajoutées dans le conteneur. |

Apple container n'accepte pas la surcharge `workspace_storage` de Podman. Chaque
session obtient un espace de travail isolé géré par l'environnement d'exécution.

L'assistant de nouvelle session du TUI n'utilise pas `cpus` et `memory` comme
sélection initiale. Il part de l'allocation mémorisée pour le Mac, ou de la base
de 4 CPU / 8 GiB si aucune n'a été mémorisée. Choisir **Enregistrer comme
dimensionnement par défaut** enregistre la valeur par défaut choisie pour cet
hôte. L'allocation par session choisie l'emporte sur ces valeurs de repli du
backend définies au niveau de la cible.

Mjolnir répartit le budget des conteneurs Apple en fonction du CPU et de la RAM
physiques du Mac, et non de chaque VM indépendamment. Il réserve un cinquième de
la RAM physique à macOS et additionne les limites configurées de chaque
conteneur qu'il possède. L'interface indique la RAM réellement restante : la
compression de la mémoire et les pages récupérables ne comptent pas comme une
capacité supplémentaire. Un lancement qui dépasserait ce budget de RAM est
refusé, y compris une reprise ou un déplacement vers une cible Apple container.
Les VM d'Apple ne rendent pas la mémoire libérée à macOS. Une surallocation du
CPU produit un avertissement et le lancement se poursuit. Docker et Podman sur
le même Mac autorisent eux aussi la surallocation de la RAM avec un
avertissement. Mjolnir n'arrête jamais automatiquement une session pour faire de
la place.

Apple container participe au téléchargement d'images en arrière-plan du démon
comme Podman et Docker : une image configurée que l'hôte ne possède pas est
téléchargée quelques secondes après le démarrage du démon, et un tag mobile
éligible est actualisé toutes les heures, avec `container image inspect`
et `container image pull`. Il évalue aussi `pull_policy` lors du
provisionnement de chaque session, de sorte qu'une actualisation d'image
éligible a toujours lieu au lancement.

## L'exécuter sur un autre Mac

L'environnement d'exécution peut se trouver sur une machine SSH, ce qui permet à
un contrôleur Linux — ou à un Mac Intel — d'utiliser le Mac Apple silicon voisin :

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Installez l'environnement d'exécution sur le Mac distant en suivant les
[instructions d'installation](https://github.com/apple/container#initial-install).
Mjolnir démarre le service sur le Mac distant lorsqu'une session en a besoin et
exécute `container` avec le `PATH` système du Mac, qui inclut `/usr/local/bin`.
Vérifiez la configuration avant d'ajouter la machine :

```console
ssh mac.example.com /usr/local/bin/container --version
ssh mac.example.com /usr/local/bin/container system status --format json
```

Lorsque vous enregistrez cette machine, Mjolnir la sonde via SSH — `uname -sm`,
`sw_vers -productVersion`, `container --version` et
`container system status --format json`. Les services en cours d'exécution
comme arrêtés sont éligibles dans **Paramètres → Environnements d'exécution**.
`mj doctor` la vérifie de la même façon. Chaque commande de la session s'exécute
sur ce Mac ; le contrôleur a besoin de `ssh`, mais d'aucun environnement
d'exécution de conteneurs local. Le Mac et son service de conteneurs restent en
fonctionnement lorsque les sessions s'arrêtent.

## Vérifier de bout en bout

Exécutez les vérifications statiques, puis activez le test de fumée jetable :

```console
mj doctor --json
mj doctor --json --smoke
```

Le test de fumée utilise l'image configurée de la cible, crée un conteneur
jetable, y exécute `true` et le supprime. S'il n'existe aucun environnement
d'exécution `apple-container`, doctor utilise une petite image standard. Le test
de fumée démarre un service arrêté.

Au lancement, Mjolnir vérifie le service, prépare l'image, crée le conteneur
étiqueté, installe ou découvre Git et le pont ACP choisi, et clone le
[bundle](/fr/workspaces-bundles/) configuré sous `/workspace`. Les mêmes règles
de [point de contrôle vérifié et de reprise sur une cible neuve](/fr/durability/)
que pour les autres cibles isolées s'appliquent.

Consultez [Cibles conteneur](/fr/containers/) pour l'actualisation des images,
le cache de clones, les répertoires attachés, les identifiants et le comportement de
récupération communs à tous les environnements d'exécution de conteneurs.
Consultez [Images personnalisées](/fr/custom-images/) avant de remplacer l'image
d'agent de référence.
