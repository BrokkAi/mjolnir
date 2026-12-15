---
title: Durabilité et récupération
description: Comprendre comment les journaux, les points de contrôle, l'arrêt et la reprise, la survie des workers, l'adoption des orphelins et les mises à niveau protègent une session Mjolnir.
sourceHash: "d65abb98e10d"
---

Mjolnir sépare une session logique de la cible qui l'exécute actuellement. Le
worker côté cible rend durable l'activité en cours ; une archive de récupération vérifiée
permet au contrôleur de recréer la session après l'arrêt ou la perte de cette cible.

Ces couches sont complémentaires. Un worker actif possède le journal et la file
d'attente les plus récents. Une archive de récupération est le point le plus récent détenu par le contrôleur à partir duquel une nouvelle
cible peut être construite. Le travail plus récent que cette archive n'est récupérable que tant que la
cible d'origine et le stockage de son worker existent encore.

## Le journal côté cible

Chaque worker de session détient, sur sa cible, un journal d'événements ordonné en ajout seul et un
snapshot opérationnel compact. Les commandes et les observations y deviennent durables
avant que le worker n'en accuse réception. Cela inclut les prompts en file d'attente : un
prompt accepté derrière un tour actif ne dépend donc pas d'un terminal ou d'une connexion
web ouverts.

Les enregistrements du journal portent un numéro d'ordre et une empreinte de leur contenu. Au démarrage, le worker
charge son snapshot durable, valide et rejoue uniquement la queue de crash bornée
qui le suit, et sert l'historique plus ancien à partir des segments du journal lorsque le
contrôleur le demande. Les enregistrements actuels de Mjolnir 2 sont autodescriptifs : l'empreinte
de chaque enregistrement vérifie cet enregistrement, tandis que des frontières ordonnées prouvent quel préfixe exact un
contrôleur ou un point de contrôle a accepté. Les anciens enregistrements chaînés restent lisibles,
mais la nouvelle documentation ne doit pas traiter le journal actuel comme une seule chaîne
de hachage.

Le contrôleur matérialise les événements du journal dans sa base de données locale des sessions et
accuse réception d'une frontière vérifiée. Les workers actuels peuvent alors abandonner l'historique
du journal jusqu'à cet accusé de réception. Les reçus de reprise des déplacements et les preuves d'utilisation
des sessions natives ont leur propre conservation durable et n'exigent pas de garder
tout le journal. Les workers plus anciens conservent leur politique de conservation liée aux points de contrôle
jusqu'à leur mise à niveau.

## Le travail en file d'attente se poursuit dans l'ordre

Le worker promeut les prompts en file d'attente un par un, dans l'ordre où ils ont été
acceptés. Fermer la TUI avec `prefix+q`, fermer un onglet du navigateur ou arrêter le
démon contrôleur ne retransforme pas ces prompts acceptés en brouillons
côté client.

La file d'attente patiente derrière un prompt actif, un changement de configuration, une barrière
de point de contrôle ou une opération de fermeture. Le travail démarré par l'agent et les commandes en arrière-plan
comptent aussi comme du travail actif ; Mjolnir ne déclare pas une session au repos simplement parce que le
dernier prompt de l'utilisateur semble terminé.

## Objectifs Codex à travers les redémarrages

Un `/goal` actif garde la session occupée entre les tours natifs, même après la fin du
prompt initial. Les mises à niveau automatiques du worker et les exports de bundle en direct attendent
que l'objectif soit mis en pause ou terminé. Les workers plus anciens qui ne peuvent pas signaler l'état des objectifs
ne sont pas remplacés automatiquement.

Après un redémarrage de récupération inévitable, Mjolnir observe toute continuation native
et reprend un objectif actif au repos sans réinitialiser son budget ni son utilisation.
Les objectifs en pause, bloqués, limités, terminés et effacés restent inactifs.

Un **Redémarrer** ou un **Reprendre** explicite met en pause un objectif actif avant d'ouvrir la
session native. Utilisez l'indicateur de question **!** pour répondre à **Reprendre cet objectif ?**
dans la zone du prompt. Choisir **Laisser en pause** ou annuler le laisse en pause.
Si un modèle enregistré doit être remplacé, choisissez ce modèle avant de reprendre l'objectif.

## Ce que contient un point de contrôle de récupération

Une barrière de point de contrôle attend la fin des commandes antérieures ayant des effets et de tout tour
démarré par le harness. Une fois admise, elle gèle brièvement le nouvel envoi ACP à une
frontière d'événements précise pendant que Mjolnir capture l'état nécessaire à une archive
cohérente.

L'archive contient :

- la transcription canonique et l'état de la session à la frontière capturée ;
- les prompts en file d'attente et les changements de configuration en file d'attente ;
- le delta commité de chaque dépôt et les modifications indexées et non indexées des fichiers suivis (ajoutez d’abord les fichiers non suivis à Git ; les fichiers ignorés ne sont pas conservés) ;
- un ensemble, défini par liste d'autorisation, d'artefacts de session natifs pour le harness choisi,
  y compris l'objectif Codex choisi et son budget et sa comptabilité ; et
- des manifestes décrivant la session, le bundle, la provenance de la cible, les versions et les
  empreintes des contenus.

Les identifiants et la configuration des harness sont exclus des artefacts natifs
des points de contrôle. Ils sont fournis de nouveau à partir du profil choisi côté contrôleur
lorsqu'une cible est reprise. Les origines de dépôt contenant des identifiants intégrés
sont aussi refusées ou masquées à la frontière de l'archive.

Les points de contrôle protègent les espaces de travail de projet. Les paquets installés, le reste du
répertoire personnel de l'utilisateur de la cible, `/tmp`, les couches de conteneur et les autres fichiers situés hors de
l'espace de travail de projet déclaré sont éphémères. Les répertoires attachés ne remplacent pas
le stockage de l'espace de travail de projet ; copiez les résultats durables dans un dépôt
de projet ou faites-en un push vers un dépôt distant.

### Fichiers temporaires et récupération EC2 S3

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contient les fichiers temporaires volumineux, les preuves et les reçus. Il est exclu de Git et des miroirs de points de contrôle du démon. Déplacer vers une autre machine le transfère directement ; Suspendre l'abandonne après confirmation de l'abandon de keep.

Sur les cibles EC2 Spot, `.mj/keep` est synchronisé avec S3 par défaut ; sur les autres cibles EC2, activez-le avec `keep_s3 = true` (le paramètre de la cible EC2 ; Automatique l’active sur Spot) ou `mj ec2 create --keep-s3`. Le bucket par défaut, `mj-keep-<account-id>-<region>`, est créé au besoin avec l'accès public bloqué, le chiffrement AES-256 par défaut, le versionnement désactivé et une règle d'annulation des uploads multipart incomplets après un jour. Remplacez-le avec `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]` ; utilisez `keep_bucket = "off"` ou `--keep-bucket off` pour désactiver la synchronisation, y compris sur Spot.

Le démon présigne des URL de courte durée avec ses identifiants AWS et les envoie par le relay SSH ; aucun rôle IAM d'instance n'est requis. Le worker envoie directement à S3 les fichiers modifiés à la connexion, à la fin d’un tour, lors d’un changement de référence ou de commit Git et lors d’un avis d’interruption Spot, en multipart au-delà de 16 MiB ; le démon termine les uploads multipart et supprime les clés retirées. Après la perte d'un hôte EC2, le remplacement automatique ou `mj resume` sur toute cible télécharge les fichiers enregistrés et vérifie leur SHA-256 avant de démarrer le worker. Si le téléchargement ou la vérification échoue, Reprendre s'arrête avant le démarrage du worker, empêchant un répertoire vide d'écraser S3. La barrière après perte Spot préserve le préfixe ; une suspension ou destruction volontaire, ou un déplacement vers une cible sans configuration keep S3 correspondante, supprime le préfixe de session et les uploads multipart incomplets.

## Vérification avant le démontage

La cible construit l'archive et indique son SHA-256. Après le transfert, le
contrôleur compare les octets reçus à cette empreinte, valide la structure de l'archive
et l'empreinte de chaque contenu, et enregistre la frontière exacte du journal ainsi que
l'empreinte de frontière qu'elle couvre. La restauration effectue la même vérification de structure et
de contenu avant de modifier une destination.

Seule une archive vérifiée et installée avec succès fait avancer le plancher de récupération
du worker. Si l'export, le transfert, la vérification ou la persistance échoue, l'archive
précédente reste en place et la cible active reste utilisable. Mjolnir ne
supprime pas une cible simplement parce qu'un point de contrôle a été tenté.

## Enregistrer un point de contrôle de récupération

La suspension enregistre un point de contrôle de récupération vérifié avant de libérer l'environnement.
Les sessions en cours publient des points de contrôle à chaud incrémentaux dans le stockage local `session-mirrors/` du démon lors de la connexion du worker, de la fin d'un tour, d'un changement de référence ou de commit Git, d'un avis d'interruption EC2 Spot et d'une suspension explicite. Le travail postérieur au dernier miroir publié peut encore être perdu si la cible disparaît. La commande explicite de point de contrôle a été supprimée.

Le déplacement, le redémarrage de l'agent et l'export d'une session active sous forme de bundle utilisent toujours leurs
chemins de point de contrôle existants. Si le disque d'une cible est définitivement perdu, le travail effectué depuis
le dernier point de contrôle enregistré est perdu avec lui ; les redémarrages du démon et les plantages du worker
continuent de se rétablir à partir du journal durable du worker tant que le disque survit.

## Détacher, suspendre, détruire et reprendre sont des opérations différentes

**Détacher** ne ferme que le client courant. Le démon, le worker, le harness et la
file d'attente continuent de fonctionner. Dans la TUI, utilisez `prefix+q` ; exécuter `mj` plus tard vous reconnecte.

**Suspendre la session…** (`prefix+shift+x`) préserve la session logique. Une
suspension normale enregistre son intention,
crée ou réutilise en toute sécurité une archive vérifiée, ferme et scelle le relais à la
frontière capturée, et seulement ensuite supprime exactement la cible gérée. Si un
point de contrôle échoue, la suspension échoue sans rien détruire et peut être relancée. Un redémarrage du
contrôleur peut poursuivre une transition de fermeture enregistrée auparavant.

**Reprendre** provisionne une nouvelle cible choisie, vérifie et restaure
l'archive, prépare de nouveau les identifiants actuels et reconnecte la session logique. Vous
pouvez choisir une autre cible et un autre profil compatibles. Le parcours de reprise demande
si le travail en file d'attente archivé doit être démarré ou abandonné.

**Déplacer** combine une interruption vérifiée, un point de contrôle, le démontage de la source et la
reprise en une seule opération détenue par le démon. Il est disponible pour une session active
lorsque vous changez sa cible, son profil ou les deux. La préparation vérifie la compatibilité
avant l'interruption du tour actif, et la confirmation prend explicitement acte de
cette interruption.

Un déplacement qui conserve la même cible, les mêmes répertoires attachés et la même
allocation de ressources ne remplace que le harness, sur place. Le conteneur ou la racine du worker
bare, l'espace de travail, les fichiers non suivis et les caches de compilation sont conservés ; l'ancien
démon du worker et le répertoire personnel du profil sont supprimés dans l'environnement existant, le
nouveau profil y est préparé, et l'état du harness est restauré à partir du
point de contrôle. La mémoire des processus en cours d'exécution est tout de même perdue, car l'ancien processus
du harness est arrêté.

Un déplacement qui change la cible reconstruit toujours l'environnement à partir du
point de contrôle. Un tel déplacement ne préserve ni la mémoire des processus en cours d'exécution, ni les paquets
installés, ni les couches de conteneur, ni les fichiers arbitraires situés hors de l'espace de travail déclaré.

Si un échange sur place échoue, ou si le démon redémarre pendant qu'il s'exécute, Mjolnir ne
réessaie pas sur place : il libère l'environnement et laisse la session arrêtée
avec son point de contrôle vérifié, afin que vous puissiez relancer le déplacement ou reprendre avec les
paramètres précédents.

Les mêmes règles de compatibilité entre cible et profil que celles de la reprise s'appliquent toujours.

La confirmation du déplacement liste les prompts et les commandes de configuration en file d'attente. Abandonner
est le choix par défaut et restaure la destination à l'état inactif. Si vous choisissez Démarrer, le
démon attend que la destination soit prête et vérifiée avant d'admettre dans l'ordre les
commandes conservées. Un prompt actif interrompu n'est jamais rejoué.

Le dimensionnement des ressources est hérité de la source, sauf si l'appelant
l'efface explicitement ; les répertoires attachés restent liés à l'espace de travail. Un déplacement annulé ou
échoué qui conserve un point de contrôle est affiché avec Réessayer le déplacement et Reprendre avec les
paramètres précédents. Si l'admission de la file d'attente a déjà commencé, la récupération conserve la même
destination durable et le même choix de file d'attente, et refuse de rejouer sur un relais
de remplacement.

Lorsque le même harness est choisi, Mjolnir restaure l'état de sa session native défini par liste
d'autorisation et vérifie que la session native attendue s'est ouverte. Lorsque le
harness change, Mjolnir démarre une nouvelle session native et génère une
note de passation de taille limitée, sans outils, à partir de la transcription canonique. Le travail en file d'attente que
vous choisissez de conserver est rejoué dans le nouveau relais.

**Conditions de la note de passation entre harness.**

La note de passation est une inférence directe, sans outils. Mjolnir choisit un profil configuré
doté d'un modèle utilitaire utilisable et tient compte de son quota avant la préférence de fournisseur.
Au sein d'une même classe de quota, l'ordre de préférence est Codex GPT Luna, Muse Spark, Grok,
Kimi, puis un profil DeepSeek exécutant son modèle DeepSeek Flash le plus récent : un
profil DeepSeek sur Codex, ou un profil DSH dont l'URL de base est celle de DeepSeek,
`api.deepseek.com`, et dont `DEEPSEEK_API_KEY` est défini.
Un profil Codex Z.ai (GLM) n'est pas un modèle utilitaire. Les versions des modèles sont résolues
à partir des catalogues en direct des fournisseurs. Les profils Claude ne sont pas des modèles utilitaires : une configuration
uniquement Claude a besoin d'un autre profil pris en charge pour que la note de passation entre harness puisse fonctionner.

La conversation visible et l'état déclaré des dépôts survivent à un changement de harness ;
l'état privé du harness n'est pas traduit dans l'historique natif d'un autre harness.
Le déplacement restaure le harness à partir du point de contrôle au lieu de transférer des processus
actifs, qu'il conserve ou non l'environnement.

**Détruire la session…** supprime définitivement l'enregistrement de la session, l'environnement et
l'archive de récupération, sans prendre de nouveau point de contrôle. Mjolnir indexe la
conversation dans l'index de l'historique avant de supprimer l'enregistrement. La conversation
archivée reste consultable par recherche et peut servir de point de départ à une nouvelle session via
`mj resume --history <id>`, mais elle ne peut pas restaurer la copie de travail supprimée ni les fichiers
qui n'ont jamais fait l'objet d'un push ou d'un export.

Un clone géré indépendant possède ses propres branches. La suspension vérifie un
point de contrôle avant de supprimer le clone, et Reprendre le recrée à partir de la source
et du travail Git enregistré. Détruire supprime cette copie de récupération et peut perdre du travail
qui n'a pas fait l'objet d'un push. Les anciennes sessions à arbre de travail lié conservent leur branche
dans le dépôt source ; leur boîte de dialogue de destruction peut aussi supprimer cette branche.

Lorsqu'une suspension échoue, **Abandonner les modifications depuis le point de contrôle…** a une portée plus étroite : elle
exige une archive vérifiée existante, saute le nouveau point de contrôle, démonte
la cible actuelle et laisse la session pouvant être reprise à partir de cette archive plus ancienne.
Elle demande une seconde confirmation avant de s'exécuter. Tout travail postérieur à cette archive peut être perdu.

Les commandes de session et les écrans de confirmation sont décrits dans
[Cycle de vie des sessions](/fr/sessions/).

## Ce qui survit à une défaillance

| Défaillance ou action | Ce qui se passe |
| --- | --- |
| La TUI se détache ou le navigateur se ferme | Le worker, le harness et la file d'attente durable continuent |
| `mj daemon stop` ou redémarrage du contrôleur | Les workers des cibles détachés continuent ; un nouveau démon se reconnecte et rattrape son retard à partir de leurs journaux |
| L'hôte du contrôleur est indisponible | Les workers distants peuvent poursuivre le travail déjà en file d'attente ; les cibles locales dépendent toujours du maintien de cet hôte en fonctionnement |
| Le processus du worker meurt ou ne répond plus | Mjolnir le diagnostique, redémarre un worker dont la mort ou l'absence de réponse est confirmée, et récupère l'état du relais à partir du snapshot et du journal présents sur la cible |
| La cible est perdue | Reprendre peut récupérer le dernier miroir vérifié côté contrôleur |
| Interruption EC2 Spot | L’avis IMDSv2 déclenche l’envoi du miroir et, si activé, de keep vers S3 ; `--auto-replace` provisionne aussi un remplacement et reprend les sessions |
| L'état du contrôleur perd la trace d'une cible gérée toujours en cours d'exécution | `mj recover scan` peut trouver l'orpheline et `mj recover adopt` peut la réintégrer |

Si l'historique natif du fournisseur a disparu et qu'aucun point de contrôle de récupération correspondant n'existe,
la reprise laisse la session en `Error` et conserve la copie de travail et la transcription
Mjolnir. Relancer `mj resume` ne recrée pas cet historique. Récupérez la
copie de travail dans une nouvelle session comme décrit dans
[L'historique natif est absent, mais la copie de travail a survécu](/fr/troubleshooting/#lhistorique-natif-est-absent-mais-la-copie-de-travail-a-survécu).

Mjolnir est prudent avec les redémarrages à chaud : il ne tue pas un worker simplement
parce qu'une connexion a échoué. Il distingue un worker mort, une poignée de main
sans réponse, un worker qui récupère encore son journal et un processus actif dont le
transport est temporairement indisponible.

Pour trouver les ressources gérées non suivies :

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
```

Si le stockage du démon a été perdu et que le worker ne conserve plus son journal
depuis le début, l'adoption attend un moment de repos et récupère l'état opérationnel
actuel du worker à ce moment-là. Toute la transcription jusqu'à cette coupure de récupération
est omise, y compris les événements sans accusé de réception encore lisibles sur le worker.
La transcription récupérée affiche « Historique antérieur à la récupération indisponible. » L'adoption
fait avancer l'accusé de réception du worker jusqu'à la coupure, de sorte que ces événements omis peuvent
ensuite être abandonnés. La conversation native de l'agent, la configuration actuelle,
les questions en attente et le travail en file d'attente sont préservés. Les workers dont le journal remonte encore
jusqu'à son début restaurent à la place la transcription complète.

Les ressources plus anciennes sans métadonnées de propriété actuelles peuvent en plus nécessiter
`--profile` et `--bundle`. L'adoption est préférable à la destruction lorsque la
ressource peut contenir du travail absent d'une archive de récupération. Consultez le parcours
de récupération dans [Dépannage](/fr/troubleshooting/).

## Les mises à niveau attendent un worker au repos

Au lancement, le démon capture les binaires de worker disponibles. Il utilise ces
mêmes builds pour les nouvelles sessions, la récupération et les mises à niveau jusqu'à son redémarrage ; recompiler
ou remplacer des fichiers sur le disque ne change pas les workers d'un démon en cours d'exécution. Redémarrez
le démon pour adopter les builds de worker nouvellement installés.

Le démon compare chaque worker connecté avec son build capturé. Un worker
obsolète est remplacé sur place
uniquement à un moment de repos : aucun prompt actif, aucun tour autonome du harness, aucun prompt
en file d'attente, aucun outil au premier plan, aucun shell de l'utilisateur, aucun terminal de l'agent, aucune commande en arrière-plan ni
aucune barrière de point de contrôle.

Remplacer un worker met aussi fin à son pont ACP : une session qui n'est jamais
au repos garde donc son worker actuel plutôt que de sacrifier du travail en cours. Les mises à niveau
échouées sont relancées avec un délai d'attente croissant et borné. La prochaine reprise d'une session arrêtée
provisionne toujours une nouvelle cible et installe le worker capturé par le démon.

Les protocoles de relais et les schémas d'archive sont versionnés. Un build qui ne peut pas comprendre
en toute sécurité un format stocké signale une erreur de compatibilité explicite au lieu de
tenter une conversion partielle. Maintenez le contrôleur à jour avant de compter sur
une archive de longue durée pour une reprise après sinistre.
