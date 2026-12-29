---
title: Environnements de projet
description: Déclarer les outils d'un dépôt avec mise, et construire des images à partir de cette recette avec mj image build.
sourceHash: "5cad1238ec91"
---

Un dépôt indique les outils dont ses sessions ont besoin avec [mise](https://mise.jdx.dev/),
un gestionnaire de versions d'outils. Les sessions en conteneur installent ces outils après le
clonage, en arrière-plan pendant que l'agent démarre. Pour des démarrages plus rapides,
`mj image build` construit une image à partir de la même recette et l'enregistre pour le
projet.

## Déclarer les outils

mise lit `mise.toml` à la racine du dépôt :

```toml
[tools]
node = "24"
python = "3.13"
"cargo:cargo-nextest" = "0.9.143"

[bootstrap.packages]
# System packages, installed with the image's package manager.
"apt:libssl-dev" = "latest"
"apt:pkg-config" = "latest"
```

Il lit aussi les fichiers de version que de nombreux dépôts possèdent déjà :
`rust-toolchain.toml` (ou `rust-toolchain`), `.nvmrc`, `.node-version`,
`.python-version`, `.ruby-version`, `.go-version` et `.tool-versions`. Un
dépôt qui n'a que ces fichiers n'a pas besoin de `mise.toml`. Un `mise.lock` placé à côté de
la recette épingle les URL de téléchargement et les sommes de contrôle.

## Ce qui se passe au démarrage d'une session

Sur une cible conteneur (Podman, Docker, Apple container, leurs variantes SSH et
Nitro), après le clonage de chaque dépôt, le worker demande à mise ce qui manque à chaque
copie de travail dotée d'une recette. C'est la courte étape « Installer les outils du
projet » du lancement. Le worker utilise le `mise` de l'image s'il y en a un et,
sinon, installe la version de mise épinglée par Mjolnir et vérifiée par somme de contrôle. Les outils installés
sont dans le `PATH` de l'agent et de ses commandes, grâce au répertoire des shims de mise.

Si rien ne manque, comme sur une image construite à partir de la recette, rien d'autre ne
se passe. mise ne peut pas dire si une commande `[hooks] postinstall` s'est exécutée : une
recette qui en contient une n'est donc considérée comme satisfaite que sur une image construite à partir d'exactement cette
recette. Sinon, l'agent démarre immédiatement et le worker exécute, en
arrière-plan, dans chaque copie de travail qui en a besoin :

    mise bootstrap packages apply --yes
    mise install

L'agent reçoit deux messages par sa boîte aux lettres, celle qui transmet aussi les
rapports des sous-agents. Le premier, qui l'attend à son démarrage, liste ce qui est
en cours d'installation et avertit que les commandes qui ont besoin de ces outils peuvent attendre ou échouer
jusqu'au second. Le second indique que l'installation est terminée, ou nomme la commande
en échec et le fichier journal, `project-tools.log` dans le répertoire du worker de la
session, afin que l'agent puisse corriger la recette et relancer `mise install`. Un
échec affiche aussi un avis dans la session ; la session elle-même n'est
pas affectée. Fermer la session arrête l'installation.

Les sessions Windows locales et SSH reçoivent les mêmes racines de copies de
travail que les sessions en conteneur. Le worker fait confiance à chaque copie
de travail du projet pour la session, vérifie ce qui manque et exécute
`mise install`. Une commande `[hooks] postinstall` s'exécute sous le compte
Windows à chaque nouveau démarrage, même lorsque les outils sont déjà
installés. Les sessions en conteneur appliquent en outre les paquets système de
la recette.

Les paquets système exigent les droits root, dont disposent les sessions Podman ; sur Docker et Apple
container, l'utilisateur de l'image doit être root ou disposer de `sudo` sans mot de passe. Les sessions sur des cibles
bare POSIX omettent cette étape.

L'installation s'exécute dans chaque nouveau conteneur : le téléchargement d'une chaîne d'outils à froid est donc
répété à chaque session. Rust et Node sur l'image par défaut prennent environ vingt
secondes ; les grosses recettes prennent plusieurs minutes. Construisez une image pour l'éviter.

## Construire une image de projet

Nommez un registre une fois pour toutes, dans `~/.config/mjolnir/config.toml` :

```toml
[images]
repository = "ghcr.io/your-org/mj-images"
```

Puis, depuis l'intérieur du dépôt :

    mj image build

mj construit sur l'hôte d'une cible conteneur (par défaut la cible de la session ou celle que vous avez
mémorisée) avec le moteur de conteneurs de cet hôte. La base est l'image configurée de la
cible, épinglée par digest, plus mise et la recette. Le
tag est un hachage de toute l'entrée de construction : la même recette sur la même base
et la même plateforme donne donc toujours le même tag ; si ce tag se trouve déjà dans le
registre, mj le télécharge au lieu de construire. L'image est poussée vers le registre et enregistrée
pour le projet et la plateforme :

```toml
[images.bundles.my-project]
"linux/amd64" = "ghcr.io/your-org/mj-images/my-project:0123456789abcdef"
```

Les nouvelles sessions de ce projet sur une cible de cette plateforme exécutent l'image enregistrée
au lieu de l'image de la cible. Dans ces sessions, l'étape « Installer les outils du projet »
trouve tout déjà installé, et l'agent ne reçoit aucun message à ce sujet. Supprimez l'entrée pour
revenir à l'image de la cible.

Options : `--target` choisit la cible dont l'image sert de base et dont l'hôte
construit, `--bundle` le projet pour lequel l'enregistrer, `--name` le nom de l'image
(par défaut : l'identifiant du projet), et `--print` affiche le Containerfile généré
sans construire. Pour Nitro, mj construit sur une cible conteneur configurée pour
la même plateforme et indique quel constructeur il a choisi. Construisez chaque image Nitro
pour l'architecture de l'hôte. Les sessions s'exécutent en root à l'intérieur de l'invité.

Le push et le téléchargement utilisent la connexion au registre propre au moteur sur cet hôte. Si le
registre refuse, l'erreur affiche la commande de connexion à exécuter sur cet hôte, par exemple
`podman login ghcr.io` ou `ssh host podman login ghcr.io`. Nitro télécharge avec
crane en root sur l'hôte. Pour un registre privé, exécutez
`ssh host sudo crane auth login ghcr.io -u <user> --password-stdin`, en remplaçant
l'hôte, le registre et les identifiants.

`mj ec2 create` préchauffe l'image de base et les images de bundle attribuées à la plateforme du nouvel
hôte. Le processus d'actualisation récupère les images obsolètes sur Nitro une fois que
tous les téléchargements pour cet hôte ont réussi. Les images utilisées par des bacs à sable conservés ou par des remplacements
de racine préparés restent disponibles.

`mj image status` indique, pour chaque plateforme enregistrée, si l'image correspond toujours
à la recette actuelle (`current` ou `recipe changed`), ou `unknown` lorsque
aucune cible n'identifie la base. Passez `--target` pour la déterminer. Lorsqu'une cible Nitro
n'a aucun constructeur disponible pour la plateforme, l'état liste tout de même ses attributions
avec la fraîcheur `unknown (no builder for <platform>)`.

## Cache de compilation partagé sur Nitro

Chaque bac à sable Nitro conserve son cache de compilation mbx dans sa VM. Utilisez un dépôt distant S3
pour réutiliser les résultats de build Rust et C/C++ publiés par la CI :

```sh
mj ec2 create c8id.4xlarge --zone us-east-1a --runtime nitro --cpus 4 --memory-gib 8 \
  --mbx-remote s3://your-build-cache/mbx
```

Mjolnir crée ou réutilise un profil d'instance EC2 en lecture seule et enregistre le
dépôt distant dans la configuration de la machine. Utilisez `--mbx-remote-region` si le
bucket se trouve dans une autre région. Si AWS refuse la configuration ou le rattachement du profil,
Mjolnir signale le refus et crée l'hôte avec le dépôt distant désactivé.

Pour un hôte existant, rattachez un profil d'instance et définissez les mêmes clés dans
`~/.config/mjolnir/config.toml` :

```sh
aws ec2 associate-iam-instance-profile --instance-id i-0123456789abcdef0 \
  --iam-instance-profile Name=your-nitro-cache-reader
```

```toml
[machines.nitro-builder.build_cache]
remote = "s3://your-build-cache/mbx"
remote_region = "us-east-1" # Optional. Defaults to the Nitro host's region.
```

Un rôle que vous rattachez vous-même a besoin de `s3:GetObject` pour les objets situés sous le préfixe
du cache et de `s3:ListBucket` sans condition sur le bucket du cache. S3 peut signaler
un objet manquant comme AccessDenied lorsque le rôle ne peut pas lister le bucket.
Le proxy Nitro n'expose jamais la liste du bucket aux invités. Vérifiez l'accès
de l'hôte avec `mj doctor`. [Autorisations S3 GetObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObject.html)

L'espace de noms vaut par défaut le `owner/repository` GitHub tel qu'il est écrit dans le
paramètre `github` du bundle, casse comprise. Définissez `mbx_namespace` sur un dépôt du bundle
pour le remplacer ou pour activer un dépôt local sans source GitHub.
Utilisez la même valeur dans la CI. Un bac à sable peut lire les espaces de noms de tous les dépôts
de son bundle. Son dépôt principal fournit l'espace de noms par défaut, ou c'est le
premier dépôt doté d'un espace de noms qui le fournit lorsque le dépôt principal n'en a pas.

Seule une CI de confiance doit avoir un accès en écriture. Quiconque peut écrire peut écraser des résultats de
build qu'une autre session utilisera. Limitez les autorisations S3 du rôle de la CI
à son propre espace de noms de cache. L'hôte lit S3 avec son rôle d'instance et
sert l'invité via un proxy en lecture seule. mbx avertit au sujet du HTTP simple non authentifié
sur la liaison entre l'invité et l'hôte, car le HTTP simple ne protège pas le
trafic contre la lecture ou la modification en transit. Utilisez la liaison Nitro
privée pour cet endpoint.

Le workflow suivant suppose que votre configuration de CI a installé le `mbx`
épinglé et la chaîne d'outils du projet. Remplacez `main` par votre branche par défaut
protégée. Configurez le modèle de sujet OIDC de GitHub avec
`include_claim_keys: ["repo", "ref", "event_name"]`. La politique de confiance AWS
doit comparer l'audience à `sts.amazonaws.com` et le sujet à la
valeur exacte pour le dépôt, la branche et l'événement push de confiance. Pour un
sujet fondé sur les noms, utilisez `repo:your-org/your-repo:ref:refs/heads/main:event_name:push`.
Incluez les identifiants du propriétaire et du dépôt si votre dépôt utilise des
sujets immuables. Cela limite la portée des identifiants AWS même si quelqu'un modifie le
déclencheur du workflow. [Personnalisation du sujet OIDC de GitHub](https://docs.github.com/en/actions/reference/security/oidc#customizing-the-subject-claims-for-an-organization-or-repository)

```yaml
on:
  push:
    branches: [main]

jobs:
  seed-build-cache:
    if: github.event_name == 'push' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch) && github.ref_protected
    runs-on: ubuntu-latest
    permissions:
      contents: read
      id-token: write
    env:
      MBX_REMOTE_URL: s3://your-build-cache/mbx
      MBX_REMOTE_NAMESPACE: ${{ github.repository }}
      MBX_REMOTE_S3_REGION: us-east-1
    steps:
      - uses: actions/checkout@v6
        with:
          persist-credentials: false
      # Install the pinned mbx and build toolchain here.
      - uses: aws-actions/configure-aws-credentials@v6.3.0
        with:
          role-to-assume: arn:aws:iam::123456789012:role/your-mbx-ci-writer
          aws-region: us-east-1
      - run: mbx build --locked
```

## Limites

mise couvre les chaînes d'outils des langages, les outils en ligne de commande et les paquets système.
Tout ce qu'il ne peut pas exprimer relève d'une image personnalisée : construisez-la comme vous
le souhaitez et définissez l'`image` de la cible. mj y fournit toujours son worker et ses passerelles
de harness, et exécute toujours l'étape des outils du projet par-dessus. Consultez
[Images personnalisées](/fr/custom-images/).
