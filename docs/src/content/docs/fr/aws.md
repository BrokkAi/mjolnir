---
title: "Machines AWS EC2"
description: "Créer, lister et détruire des hôtes Podman EC2 persistants pour les sessions Mjolnir avec mj ec2."
sourceHash: "9a84b45d849e"
---

Mjolnir provisionne des hôtes EC2 persistants avec Podman. Les sessions partagent
l'hôte et le cache de compilation ; fermer une session supprime son conteneur.
L'hôte reste en place jusqu'à ce que `mj ec2 destroy` le résilie.

## Hôtes Podman persistants

Mjolnir utilise AWS SDK for Go v2 pour envoyer directement les requêtes AWS et
résout les identifiants avec la chaîne d'identifiants AWS standard. OpenSSH est
nécessaire pour gérer l'hôte. L'installation d'AWS CLI est facultative.

Le SDK n'utilise pas les identifiants `AssumeRole` mis en cache par AWS CLI et
ne demande pas de MFA via `mfa_serial`. Pour les opérations sans surveillance,
utilisez un profil IAM Identity Center (SSO) déjà connecté ou configurez
`credential_process` avec un fournisseur non interactif capable de renouveler
les identifiants.

Les hôtes EC2 et les instantanés existants réutilisent le nom de profil AWS
enregistré. En changeant de fournisseur, conservez ce nom de profil, le compte
AWS, le rôle et la région, et vérifiez que le fournisseur fournit l'identité
finale sans demander de MFA via `mfa_serial`.

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8
mj ec2 list
mj new --workspace work --profile codex --target builder --bundle project
mj ec2 destroy builder
```

Les options obligatoires `--cpus` et `--memory-gib` définissent la taille par défaut de chaque conteneur de session.

`create` lance l'image Ubuntu 24.04 officielle actuelle correspondant à
l'architecture CPU de l'instance, installe Podman en mode sans root et attend les
vérifications d'état EC2 et cloud-init. Il ajoute la machine SSH et la cible
Podman à votre configuration active, puis précharge l'image de développement de
mj via le même mécanisme d'actualisation des images que celui du démon. Une
session lancée pendant ce préchargement attend le verrou d'image partagé de mj au
lieu de démarrer un autre téléchargement. Si le préchargement échoue, la création
garde l'hôte enregistré et affiche un avertissement ; le démon peut relancer le
téléchargement. Les sessions SSH sans isolation sont désactivées pour cet hôte ;
SSH sert toujours à gérer Podman. La VM continue de fonctionner pendant la
suspension et la destruction des sessions. Ses frais de calcul à la demande, de
stockage et de réseau continuent jusqu'à ce que vous l'arrêtiez ou la
détruisiez.

Ajoutez `--spot` pour demander un hôte Spot ponctuel. Passez éventuellement
`--spot-max-price <USD/h>` ; sans cette option, le prix à la demande sert de plafond.
Les refus de capacité font passer aux préférences suivantes de type et de zone demandées.
Un prix maximal inférieur au prix Spot arrête plutôt la recherche, car AWS
garde cette demande ouverte et peut encore la satisfaire ; exécutez `mj ec2 destroy` sur
l'opération pour l'annuler. Les hôtes Spot ne peuvent être ni arrêtés ni démarrés. AWS peut les récupérer
avec un préavis d'environ deux minutes, donné sans garantie. Un surveillant IMDSv2 du démon sur chaque hôte Spot Podman actif envoie le miroir du point de contrôle à chaud et, si activé, `.mj/keep` vers S3. Ajoutez `--auto-replace` avec `--spot` pour provisionner un remplacement et reprendre automatiquement les sessions interrompues. `mj ec2 destroy` annule aussi une demande Spot
en attente. Le balisage de la demande nécessite les autorisations EC2 RunInstances et CreateTags
pour la ressource `spot-instances-request`.

Les sessions en cours publient des points de contrôle à chaud incrémentaux dans le stockage local `session-mirrors/` du démon lors de la connexion du worker, de la fin d'un tour, d'un changement de référence ou de commit Git, d'un avis d'interruption EC2 Spot et d'une suspension explicite. Le travail postérieur au dernier miroir publié peut encore être perdu si la cible disparaît.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contient les fichiers temporaires volumineux, les preuves et les reçus. Il est exclu de Git et des miroirs de points de contrôle du démon. Déplacer vers une autre machine le transfère directement ; Suspendre l'abandonne après confirmation de l'abandon de keep.

Sur les cibles EC2 Spot, `.mj/keep` est synchronisé avec S3 par défaut ; sur les autres cibles EC2, activez-le avec `keep_s3 = true` (le paramètre de la cible EC2 ; Automatique l’active sur Spot) ou `mj ec2 create --keep-s3`. Le bucket par défaut, `mj-keep-<account-id>-<region>`, est créé au besoin avec l'accès public bloqué, le chiffrement AES-256 par défaut, le versionnement désactivé et une règle d'annulation des uploads multipart incomplets après un jour. Remplacez-le avec `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]` ; utilisez `keep_bucket = "off"` ou `--keep-bucket off` pour désactiver la synchronisation, y compris sur Spot.

Le démon présigne des URL de courte durée avec ses identifiants AWS et les envoie par le relay SSH ; aucun rôle IAM d'instance n'est requis. Le worker envoie directement à S3 les fichiers modifiés à la connexion, à la fin d’un tour, lors d’un changement de référence ou de commit Git et lors d’un avis d’interruption Spot, en multipart au-delà de 16 MiB ; le démon termine les uploads multipart et supprime les clés retirées. Après la perte d'un hôte EC2, le remplacement automatique ou `mj resume` sur toute cible télécharge les fichiers enregistrés et vérifie leur SHA-256 avant de démarrer le worker. Si le téléchargement ou la vérification échoue, Reprendre s'arrête avant le démarrage du worker, empêchant un répertoire vide d'écraser S3. La barrière après perte Spot préserve le préfixe ; une suspension ou destruction volontaire, ou un déplacement vers une cible sans configuration keep S3 correspondante, supprime le préfixe de session et les uploads multipart incomplets.

La création relève aussi les limites du noyau de l'hôte pour exécuter de nombreux
conteneurs à la fois (`/etc/sysctl.d/90-mj-limits.conf` : instances et surveillances
inotify, quota du trousseau de clés) ; `mj ec2 tune <name>` réapplique ce fichier à un hôte existant.

Le type d'instance est obligatoire. `--zone` est obligatoire et fournit la région ;
`--region` peut remplacer la région déduite. `--aws-profile` choisit les identifiants AWS,
indépendamment des profils de harness de mj. Le sous-réseau par défaut doit disposer d'une
passerelle Internet ; utilisez `--subnet` pour un autre sous-réseau public de cette zone. La commande
crée une adresse IP Elastic balisée (stable lors d'un arrêt/démarrage), une clé SSH dédiée
et un groupe de sécurité qui n'autorise SSH que depuis l'adresse IPv4 publique
découverte du contrôleur, ou depuis la valeur explicite de `--ssh-cidr`. Elle exige
IMDSv2 et attache un disque racine système gp3 chiffré de 16 GiB ainsi qu'un disque
de données gp3 chiffré de 200 GiB formaté en XFS (`reflink=1`, monté sur `/mnt/ebs`).
`--disk-gib` définit la taille du disque de données, `--disk-mbps` son débit en
MiB/s et `--disk-iops` ses IOPS provisionnées.
Les options de performance omises utilisent les valeurs gp3 par défaut d'AWS (125 MiB/s et 3 000 IOPS).
AWS valide la combinaison de taille et de performances demandée par rapport à ses
[limites gp3](https://docs.aws.amazon.com/ebs/latest/userguide/general-purpose.html).
Par exemple :

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8 \
  --disk-gib 512 --disk-mbps 500 --disk-iops 12000
```

`/tmp` et `/home/ubuntu` font l'objet d'un montage lié sur `/mnt/ebs` d'après l'UUID du système de fichiers,
ce qui garde les caches de dépôts, les téléversements préparés et les fichiers temporaires hors du disque système.
Chaque hôte Podman reçoit le `mbx` épinglé de mj, sans choix d'éditeur de liens, car les
conteneurs lisent la configuration mbx de l'hôte telle quelle (consultez
[Cache de compilation](/fr/containers/#cache-de-compilation-mbx)). Sans SSD NVMe locaux, Podman utilise OverlayFS natif en mode sans root sous
`/home/ubuntu/.local/share/containers/storage` et `mbx` utilise `/mnt/ebs/mbx` sur
le volume EBS XFS.

Les instances dotées de SSD NVMe locaux, comme C8id ou M8id, utilisent automatiquement ces
SSD pour un pool ZFS entrelacé. Seuls les périphériques identifiés comme stockage d'instance EC2
entrent dans le pool ; EBS reste le disque du système et du répertoire personnel. `--zfs-cache` refuse en outre
un type d'instance dépourvu de stockage NVMe local adapté.

Le pool est monté sur `/mnt/nvme` avec la compression lz4, des enregistrements de 128 KiB,
`xattr=sa` et des temps d'accès relatifs. Les couches inscriptibles et les volumes nommés
de Podman se trouvent dans `/mnt/nvme/podman` et utilisent OverlayFS en mode sans root via
`fuse-overlayfs`. Chaque conteneur mj possède son propre volume Podman monté sur `/tmp`,
de sorte que sa couche d'espace de travail et ses fichiers temporaires utilisent tous deux le NVMe. Sur les hôtes à NVMe local, `mbx` se trouve dans
`/mnt/nvme/mbx`.

Le contenu des SSD locaux survit à un redémarrage, mais il est perdu lors d'un arrêt/démarrage, d'une mise en veille prolongée
ou d'une résiliation, y compris tous les espaces de travail des conteneurs et les volumes `/tmp`. Suspendez
les sessions vers des points de contrôle vérifiés avant d'arrêter l'hôte lorsque leur travail doit
survivre. Un service de démarrage importe le pool existant ou recrée un stockage vide
après une perte du stockage d'instance. Les services utilisateur sans root l'attendent ; les disques portant
des signatures sans rapport ne sont jamais formatés.

`list` affiche les hôtes balisés et les créations locales inachevées. Sans `--region`, il
interroge les régions de vos enregistrements de provisionnement sauvegardés pour le profil AWS choisi,
ou utilise la région par défaut configurée pour le SDK lorsqu'il n'y a aucun
enregistrement. Passez `--region` pour découvrir des hôtes créés depuis un
autre contrôleur. Ajoutez `--json` pour une sortie lisible par machine
avec `create` et `list`.

Chaque création affiche un ID d'opération et une commande de nettoyage avant d'allouer des
ressources cloud. Si l'amorçage, l'enregistrement de la cible ou une requête cloud échoue, les
ressources possédées et la clé SSH restent disponibles pour inspection. Utilisez `list`, puis
`destroy <operation-id>` pour nettoyer avant de réessayer. Une réponse de lancement perdue est
récupérable grâce aux balises AWS de la même opération ; ne relancez pas manuellement un
lancement incertain avec un nouveau jeton client. Un lancement incertain reste dans `list`
avec son jeton client et les recherches de découverte. Chaque nouvelle tentative de `destroy` recherche
à nouveau par jeton client d'instance et par balises d'opération (et par balises de demande Spot pour un
lancement Spot). Si AWS ne renvoie toujours aucune instance, l'enregistrement et les clés sont conservés.
L'inventaire des instances d'EC2 est cohérent à terme, de sorte que `destroy` conserve aussi l'enregistrement
lorsqu'il ne voit pas un ID d'instance que `RunInstances` a acquitté ; réessayez
lorsque AWS a rattrapé son retard. Une fois la résiliation confirmée, l'enregistrement conserve ce fait
afin qu'une nouvelle tentative puisse terminer un nettoyage partiel après qu'EC2 a cessé de lister la VM résiliée.
Après avoir vérifié vous-même la console AWS, `mj ec2 destroy <operation-id>
--forget-uncertain` ne supprime que l'enregistrement local de l'opération et ses clés ; il ne
supprime pas de ressources AWS et ne retire pas de configuration. Il accepte aussi un enregistrement dont
EC2 n'a pas listé l'instance acquittée. Dans ce cas, il revérifie d'abord le compte,
la région et l'ID d'instance enregistrés, et refuse tant qu'EC2 liste l'instance ; mais un
inventaire encore en retard ne peut pas prouver qu'une instance a disparu : n'utilisez cette option qu'après
avoir confirmé dans la console AWS qu'aucune instance ne s'exécute.

`destroy` accepte un nom de cible, un ID d'instance ou un ID d'opération. Il
résilie définitivement la VM gérée choisie, y compris toutes les sessions et ses disques EBS,
puis libère son adresse IP Elastic balisée et ne supprime que son groupe de sécurité
et sa paire de clés balisés, la configuration mj correspondante
et les fichiers de clés locaux. Il conserve les identifiants et la configuration jusqu'à ce que la
résiliation dans le cloud réussisse, et peut être répété après un nettoyage partiel. Il ne
résilie pas les VM dépourvues de la balise de propriété `mj:managed-by=mj-ec2`. Les enregistrements
de session d'un hôte détruit conservent leur transcription mais ne peuvent plus joindre
cet hôte ; suspendez ou détruisez d'abord les sessions si vous voulez conserver leurs données de récupération
ou leur nettoyage normal.

Les autorisations AWS comprennent la découverte des instances, images, sous-réseaux et types EC2, la
création et la suppression de paires de clés et de groupes de sécurité balisés, l'autorisation d'entrée, le lancement,
les vérifications d'état, la résiliation, l'allocation, l'association et la libération d'adresses IP Elastic, et SSM `GetParameter` pour l'image Ubuntu publique.
Aucun rôle IAM ni VPC n'est créé.
