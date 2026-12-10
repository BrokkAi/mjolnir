---
title: "Qu'est-ce que Mjolnir ?"
description: Comprendre la finalité de Mjolnir, ses limites, les harness de code pris en charge et les cibles d'exécution.
sourceHash: "b8f349cbf67d"
---

Mjolnir (`mj`) est un gestionnaire de sessions pour agents de code qui
provisionne leurs environnements d'exécution et vous permet de poursuivre le
travail d'un harness, d'un compte et d'une machine à l'autre. Il prend en charge
Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH et
Antigravity via l'Agent Client Protocol (ACP), avec un tableau de bord dans le
terminal et une interface web personnelle.

Choisissez un compte de harness indépendamment de la cible où il s'exécute.
Mjolnir provisionne des conteneurs ou des instances, synchronise les
identifiants et peut déplacer la session vers une autre cible ou un autre
harness compatible. Une reprise avec le même harness restaure l'état natif de la
session ; une reprise avec un autre harness conserve la conversation visible et
l'état du dépôt, et fournit au nouveau harness une note de passation condensée.

Mjolnir est conçu pour le moment où « un agent dans un terminal » ne passe plus
à l'échelle : plusieurs comptes, plusieurs dépôts, plusieurs machines, et un
travail qui doit continuer après la fermeture de la fenêtre du terminal.

Mjolnir 2.x est une nouvelle génération du produit. C'est un plan de contrôle
de sessions, et non la suite du client interactif 1.x. Les concepts et la
configuration d'une installation 1.x ne doivent pas être copiés dans une
configuration de version 2.

## Comment les éléments s'articulent

Une installation de Mjolnir comporte quatre parties principales :

1. Le **démon contrôleur** détient la base de données locale des sessions,
   provisionne les cibles, synchronise les identifiants et sert l'interface web.
2. Une **cible** est l'endroit où s'exécute une session : une copie de travail
   ou un clone local, un conteneur ou une machine SSH nommée, y compris un hôte
   EC2 persistant.
3. Un **worker de session** s'exécute sur cette cible à côté du harness choisi.
   Il détient la file de commandes durable et le journal des événements, et ne
   dépend donc pas d'un client terminal attaché.
4. Le **tableau de bord du terminal** et l'**interface web** sont des clients
   du démon. Détacher un client n'arrête pas la session.

Un profil choisit un compte de harness, et une cible choisit le périmètre
d'exécution. Les sessions en conteneur géré utilisent un bundle (un ensemble
nommé de dépôts) qui décrit les
dépôts de leur espace de travail ; les sessions bare choisissent à la place un
répertoire de projet existant, qui peut être un simple dossier local. Consultez [Profils et harness](/fr/profiles/), [Espaces de travail et
bundles](/fr/workspaces-bundles/) et [Cibles](/fr/targets/).

## Objectifs

Mjolnir est conçu pour :

- exécuter de nombreuses sessions simultanées et rendre durables leurs prompts,
  leur sortie et le travail en file d'attente ;
- associer les modes d'agent sans restriction à des cibles jetables et isolées ;
- enregistrer le point de contrôle d'une session dans une archive de
  récupération vérifiée et la reprendre sur une cible fraîchement provisionnée ;
- conserver un seul profil de harness canonique sur le contrôleur tout en
  synchronisant dans les sessions actives un sous-ensemble défini par une liste
  d'autorisation ;
- afficher les sessions, la capacité des cibles, le quota des comptes et l'état
  des identifiants dans un seul plan de contrôle ;
- échouer de façon visible lorsqu'un point de contrôle, une opération sur une
  cible ou un passage d'une version à une autre ne peut pas être prouvé sûr ; et
- rester utilisable par des personnes via le terminal et l'interface web, et
  par des agents de code via des diagnostics lisibles par machine et une CLI
  scriptable.

## Non-objectifs

Mjolnir ne cherche délibérément à être rien de ce qui suit :

- **Un agent de code.** Il ne planifie pas le travail, ne modifie pas le code et
  ne choisit pas de modèle à votre place. C'est le rôle du harness configuré.
- **Un programme d'installation privilégié pour l'hôte.** Il n'installe pas Podman ou
  Docker, ne modifie pas les correspondances d'ID subordonnés, ne crée pas de
  réseau AWS et ne rend pas un hôte SSH joignable. `mj doctor` vérifie les
  prérequis et indique les corrections.
- **Un outil de clonage de machine.** Il ne copie pas un répertoire personnel
  entier dans une cible. Les fichiers de démarrage du shell, les clés SSH et
  GPG, l'état de l'éditeur, la configuration cloud et les identifiants de
  paquets arbitraires sortent du contrat de préparation des profils.
- **Un service d'équipe multi-utilisateur.** Un démon par utilisateur détient le
  stockage des sessions. L'interface web est une télécommande personnelle avec
  un seul domaine de confiance pour la visionneuse, et non un système
  d'autorisation pour une équipe.
- **Un planificateur.** Mjolnir indique la capacité des cibles, mais ne répartit
  pas la charge et ne refuse pas de travail en fonction de l'utilisation.
- **Un gestionnaire de cibles sur place.** Les conteneurs et instances jetables
  sont reconstruits à partir des archives de récupération. Les paquets et
  fichiers situés hors de l'espace de travail déclaré ne font pas partie de
  l'état durable de la cible.
- **Un convertisseur de formats qui fait au mieux.** Les formats de relais et de
  récupération non pris en charge sont refusés plutôt que partiellement
  restaurés.

## Harness pris en charge

Voici les intégrations livrées aujourd'hui avec Mjolnir 2.x :

| Harness | Valeur de configuration | Identifiants | Vue du quota | État natif dans les points de contrôle | Approbations du gardien sur les cibles sans isolation |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | Oui | Oui | Oui | Oui |
| Claude Code | `claude` | Oui | Oui | Oui | Oui |
| Kimi Code | `kimi` | Oui | Oui | Oui | Oui (gardien de Mjolnir) |
| Grok Build | `grok` | Oui | Oui | Oui | Oui |
| Muse Code | `muse` | Oui | Oui | Oui | Oui |
| Muse Code (ACP natif) | `muse-native` | Oui | Oui | Oui | Oui (juge d'approbation de Muse) |
| OpenCode | `open-code` | Oui | Non | Oui | Oui (gardien de Mjolnir) |
| DSH | `dsh` | Clé d'API | Non (facturé à l'usage, affiche `API`) | Oui | Oui (gardien de Mjolnir) |
| Antigravity | `antigravity` | Connexion Google | Oui | Oui | Oui (gardien d'Antigravity) |

« État natif » signifie que Mjolnir peut reprendre la session propre au harness
lorsque le même harness est de nouveau choisi. Une reprise avec un autre harness
restaure plutôt l'espace de travail et fournit une note de passation de taille
limitée, tirée de la transcription canonique. Consultez
[Durabilité et récupération](/fr/durability/).

Antigravity utilise son propre gardien et son propre relecteur sur les cibles
sans isolation. Kimi Code, OpenCode et DSH n'ont pas de relecteur propre et exécutent
les commandes sur l'hôte sans bac à sable. Sur une cible sans isolation qui conserve les
approbations configurées, le [gardien de Mjolnir](/fr/security/#le-gardien-de-mjolnir)
examine chaque action pour laquelle ils demandent une approbation, avec le même
harness et le même modèle. L'adaptateur `muse` n'accepte actuellement qu'une
seule racine d'espace de travail : utilisez donc soit un bundle à un seul dépôt,
soit un seul répertoire de projet bare, sans répertoires attachés ;
`muse-native` accepte des racines supplémentaires.

## Machines et environnements d'exécution pris en charge

Une machine est un hôte : `local` (cet ordinateur) ou `ssh` (un hôte nommé, y
compris les hôtes EC2 créés avec `mj ec2 create`). Un environnement d'exécution
indique comment la session s'exécute sur cette machine.

| Ce que vous obtenez | Environnement d'exécution | Machine | Politique d'exécution | Périmètre de la session |
| --- | --- | --- | --- | --- |
| Copie de travail locale ou clone isolé | `bare` | `local`, sur un hôte contrôleur Linux ou macOS | Approbations configurées | Répertoire existant ou clone indépendant sous `.mj/clones/` |
| Conteneur Podman | `podman` | `local`, sous Linux ou WSL2 | Sans contrainte | Conteneur jetable |
| Conteneur Docker | `docker` | `local`, avec un démon Docker Linux joignable, y compris dans une VM sous macOS | Sans contrainte | Conteneur jetable |
| Apple container | `apple-container` | `local` ou une machine `ssh`, sous macOS 26+ avec Apple silicon | Sans contrainte | Conteneur jetable |
| Copie de travail distante ou clone isolé | `bare` | une machine `ssh`, un hôte Linux nommé | Gardien ou sans contrainte | Répertoire existant ou clone indépendant sur cet hôte |
| Podman via SSH | `podman` | une machine `ssh` | Sans contrainte | Conteneur distant jetable |
| Docker via SSH | `docker` | une machine `ssh` | Sans contrainte | Conteneur distant jetable |

« Approbations configurées » signifie que le profil du harness garde la maîtrise
de son comportement d'approbation. « Sans contrainte » signifie que Mjolnir
choisit délibérément le mode d'accès complet du harness et compte sur le
périmètre de l'environnement d'exécution pour contenir le rayon d'impact. Les
contrôles exacts et les limites imposées aux données sont documentés dans
[Limites de sécurité](/fr/security/).

Utilisez une cible bare locale lorsque vous voulez précisément que l'agent
travaille sur votre machine avec ses approbations habituelles. Utilisez un
conteneur pour un environnement jetable à accès complet. Utilisez SSH ou EC2
lorsque le travail demande un autre hôte, une autre architecture ou un autre
pool de capacité. Les exigences propres à chaque environnement d'exécution sont
rassemblées dans le [guide des cibles](/fr/targets/).

Le contrôleur, la visionneuse et le worker bare local fonctionnent sous Linux et
macOS. Sous macOS, Apple container, Docker via une
VM Linux et les cibles distantes sont également disponibles. Windows natif n'est
pas pris en charge ; exécutez plutôt Mjolnir sous WSL2.

## Où aller ensuite

- [Installez Mjolnir](/fr/install/) et suivez le [démarrage rapide](/fr/quickstart/)
  pour une première session.
- Lisez [Interface du terminal](/fr/terminal-surface/) pour découvrir le tableau
  de bord et ses touches globales.
- Consultez [Limites de sécurité](/fr/security/) avant de choisir une cible sans
  contrainte ou distante.
- Lisez [Durabilité et récupération](/fr/durability/) avant de confier un
  travail sans surveillance à une session.
- Découvrez les [notifications](/fr/notifications/), le [tableau de bord d'utilisation et le quota](/fr/usage-and-quota/), la [délégation](/fr/sessions/#fonctionnement-des-sous-agents-mjolnir) et [GitHub Watch](/fr/github-watch/).
