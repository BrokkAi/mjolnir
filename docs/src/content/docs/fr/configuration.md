---
title: "Référence de configuration"
description: "Référence complète du fichier config.toml de Mjolnir, y compris les profils, les secrets, les bundles, les machines, les environnements d'exécution, la relecture, la visionneuse, les chemins et les surcharges d'environnement."
sourceHash: "e2f81e496cfa"
---

Mjolnir conserve la configuration propre à chaque utilisateur dans `config.toml`.
Les espaces de travail, les sessions, l'historique des prompts, les choix de
ressources par session, les brouillons et les marqueurs de lecture se trouvent
plutôt dans la base de données d'état de Mjolnir ; ce ne sont pas des champs de
ce fichier.

Ouvrez **Paramètres** avec **prefix+s** pour ajouter ou modifier des profils
d'agent, des machines SSH, des projets, des surcharges d'environnements
d'exécution et des options d'interface. La palette de commandes (**prefix+:**)
propose aussi **Gérer les profils d'agent**, **Ajouter une machine**, **Gérer
les machines** et **Gérer les environnements d'exécution**. **Ajouter une
machine** demande la destination SSH d'un autre ordinateur (`user@host`, ou un
`Host` de la configuration SSH), nomme la machine d'après l'hôte, lui demande ce
qu'elle peut exécuter et ajoute les environnements d'exécution qui y sont
trouvés ; sa page indique pourquoi lorsqu'elle ne répond pas, et **Tester**
l'interroge de nouveau. Aucune commande de configuration ni modification de
fichier n'est nécessaire. **Détecter les profils** sur la page **Profils
d'agent** peut importer des comptes d'agent existants pour que vous les
examiniez.

Les cibles locales standard sont fournies automatiquement : localhost, Podman,
Docker et Apple container sous macOS. Les entrées enregistrées remplacent leurs
valeurs par défaut. Les sélecteurs de cible de création, de reprise et de
déplacement vérifient chaque cible en arrière-plan, y compris la connectivité
SSH. Les vérifications en
attente ou en échec bloquent Suivant et en indiquent la raison ; appuyez sur **prefix+shift+r** pour revérifier après la correction.
Les vérifications ne démarrent pas les services arrêtés, et le lancement
effectue une ultime vérification préalable.

Paramètres refuse de supprimer ou de réécrire une configuration utilisée par une
session active ; ajoutez une entrée de remplacement ou arrêtez d'abord la
session. Les valeurs globales par défaut et l'activation des profils restent
modifiables. **Détecter les profils** et **Détecter les environnements d'exécution** dans Paramètres relancent la découverte. Vous pouvez aussi modifier `config.toml` directement.

Si une session active fait référence à un profil, un bundle ou une cible
manquant, Mjolnir s'ouvre tout de même et signale que cette session nécessite
une réparation de configuration. Sélectionnez-la et appuyez sur Enter pour
afficher les détails de la réparation, sa transcription conservée ou Paramètres.
Le menu de session web fournit aussi des indications de réparation. Restaurez
l'entrée nommée dans Paramètres et réessayez. **Détecter les profils** peut
redécouvrir des installations, mais ne peut pas reconstruire n'importe quel
bundle ou cible personnalisée qui a été supprimé. Les autres
sessions restent accessibles, et les diagnostics de configuration ne modifient
pas l'état de cycle de vie enregistré de la session concernée.

Consultez [Profils et harness](/fr/profiles/), [Espaces de travail et bundles](/fr/workspaces-bundles/)
et [Cibles](/fr/targets/) pour les concepts sur lesquels reposent ces champs.

## Emplacement et version

Les chemins par défaut suivent les répertoires de configuration et de données du système d'exploitation :

| Fichier | Linux (répertoires XDG par défaut) | macOS |
| --- | --- | --- |
| Configuration | `~/.config/mjolnir/config.toml` | `~/Library/Application Support/mjolnir/config.toml` |
| Base de données d'état | `~/.local/share/mjolnir/mj.sqlite3` | `~/Library/Application Support/mjolnir/mj.sqlite3` |

Définissez `MJ_CONFIG_DIR` pour remplacer le répertoire de configuration ;
Mjolnir y ajoute `config.toml`. `MJ_DATA_DIR` remplace le répertoire de données.

Passez `--instance <name>` (forme courte `-i`, ou `MJ_INSTANCE=<name>`) pour
exécuter une copie entièrement isolée : la configuration, la base de données, le
démon et les journaux sont placés sous `instances/<name>` dans les répertoires
par défaut. Pour `--instance dev` :

| Fichier | Linux | macOS |
| --- | --- | --- |
| Configuration | `~/.config/mjolnir/instances/dev/config.toml` | `~/Library/Application Support/mjolnir/instances/dev/config.toml` |
| Base de données d'état | `~/.local/share/mjolnir/instances/dev/mj.sqlite3` | `~/Library/Application Support/mjolnir/instances/dev/mj.sqlite3` |

Sous macOS, la configuration et les données partagent le même répertoire
d'instance sous `Application Support`. Mettez entre guillemets les chemins qui
contiennent des espaces lorsque vous les utilisez dans un shell.
Chaque instance exécute son propre démon, si bien que des instances parallèles
ne partagent jamais de sessions. Le nom ne peut utiliser que des lettres ASCII,
des chiffres, `.`, `-` et `_`. Les variables explicites
`MJ_CONFIG_DIR`/`MJ_DATA_DIR` l'emportent toujours sur les répertoires
d'instance.

Chaque fichier actuel commence par la version de schéma requise :

```toml
version = 25
```

Les clés de premier niveau sont listées ci-dessous. L'ancien interrupteur
`[mailbox] enabled` est aussi accepté à la lecture et est enregistré sous
`[github.watch] enabled`.

| Clé | Type TOML | Obligatoire | Par défaut | Rôle |
| --- | --- | --- | --- | --- |
| `version` | entier | oui | aucune | Version du schéma de configuration ; utilisez `25`. |
| `sidebar_size` | énumération de chaînes | non | `"standard"` | Taille de la barre latérale partagée Sessions : `minimized`, `standard` ou `maximized`. |
| `language` | énumération de chaînes | non | `"auto"` | Langue de l'interface (terminal, visionneuse web et application de bureau) : `auto`, `en`, `fr`, `es` ou `pt-BR`. `auto` suit les paramètres régionaux de l'ordinateur ou du navigateur (`LC_ALL`, `LC_MESSAGES`, `LANG` ou `LANGUAGE`, ou le réglage de langue du système sous Windows et macOS) lorsque Mjolnir y est traduit, et affiche l'anglais sinon. |
| `sessions_side` | énumération de chaînes | non | `"left"` | Place la barre latérale Sessions à gauche (`left`) ou à droite (`right`). |
| `show_stopped_sessions` | booléen | non | ignorée | Retirée. Elle est acceptée à la lecture des fichiers de configuration, mais n'a aucun effet et est omise au prochain enregistrement. Les sessions suspendues sont listées dans la boîte de dialogue de reprise. Une session arrêtée dont l'échec nécessite votre intervention reste aussi dans Sessions jusqu'à ce qu'elle soit fermée, reprise ou détruite. |
| `spinner` | énumération de chaînes | non | `"scan"` | Animation d'activité : `scan`, `pulse`, `wave`, `bars`, `shimmer` ou `globe`. |
| `theme` | énumération de chaînes | non | `"midnight"` | Palette de couleurs du terminal : `auto`, `midnight`, `light`, `darcula`, `high-contrast`, `high-contrast-light`, `colorblind-dark`, `colorblind-light`, `catppuccin-mocha`, `catppuccin-latte`, `campbell`, `one-half-dark`, `one-half-light`, `solarized-dark`, `solarized-light`, `terminal-dark`, `terminal-light` ou `mono` (sans couleurs). `auto` demande au terminal sa couleur de fond au démarrage et utilise `midnight` sur un fond sombre et `light` sur un fond clair, ou `midnight` lorsque le terminal ne répond pas. Les palettes pour daltoniens distinguent les échecs des succès et des avertissements en cas de daltonisme rouge-vert ou bleu-jaune. Les palettes Campbell, One Half et Solarized correspondent aux schémas de Windows Terminal du même nom ; `terminal-dark` et `terminal-light` utilisent le fond propre au terminal et ses 16 couleurs ANSI, avec un gris neutre pour le texte secondaire. Une variable d'environnement `NO_COLOR` non vide choisit `mono`, quel que soit ce paramètre. |
| `phone` | table | non | valeurs par défaut de `[phone]` | Paramètres de la visionneuse dans le navigateur. |
| `advanced` | table | non | valeurs par défaut de `[advanced]` | Paramètres d'affichage facultatifs du terminal. |
| `notify` | table | non | valeurs par défaut de `[notify]` | Manière dont le tableau de bord du terminal signale les sessions qui vous attendent. |
| `guardian` | table | non | valeurs par défaut de `[guardian]` | Paramètres du gardien d'approbation des outils. |
| `images` | table | non | vide | Dépôt des images de projet publiées et affectations aux bundles. |
| `mcp` | table | non | vide | Serveurs MCP stdio que reçoit chaque session. |
| `review` | table | non | valeurs par défaut de `[review]` | Paramètres des relecteurs pour la relecture avant push. |
| `jev` | table | non | activé | Classification hébergée des tours et récupération de quota qui en dépend. |
| `daemon` | table | non | s'exécute sur l'hôte | Où s'exécute le démon : sur cet ordinateur, dans un conteneur ou sur un hôte SSH. |
| `sessionwiki` | table | non | valeurs par défaut de `[sessionwiki]` | Index de l'historique des sessions et archivage automatique. |
| `keys` | table | non | valeurs par défaut de `[keys]` | La touche préfixe et les raccourcis de chaque commande. |
| `profiles` | table de tables nommées | non | vide | Comptes et répertoires personnels de harness nommés. |
| `bundles` | table de tables nommées | non | vide | Ensembles de dépôts nommés pour les cibles gérées. |
| `github` | table | non | App absente ; surveillance activée | Identifiants de la GitHub App et paramètres de la surveillance des événements. |
| `machines` | table de tables nommées | non | vide | Hôtes nommés sur lesquels s'exécutent les sessions. `local` est implicite, même lorsqu'il est absent. |
| `targets` | table de tables nommées | non | vide | Environnements d'exécution nommés, chacun désignant la machine sur laquelle il s'exécute. |
| `subagents` | table | non | valeurs par défaut de `[subagents]` | Choix de tâches et limites globaux pour les agents enfants appartenant à Mjolnir. |
| `build_cache` | table | non | aucune | Entrée de compatibilité héritée. Une désactivation globale est migrée vers les machines existantes et omise à l'enregistrement. |

L'écran Paramètres du terminal regroupe la touche préfixe, `language`,
`sessions_side`, `spinner` et `theme` sous **Interface**. Il s'agit d'un
regroupement de présentation : le préfixe reste à `keys.prefix`, tandis que les
quatre autres champs restent au premier niveau de `config.toml`.

Un fichier absent ou vide est traité comme la configuration par défaut en version 25.
Les versions plus anciennes reçoivent les valeurs par défaut en mémoire et sont
mises à niveau au prochain enregistrement ordinaire. Les champs inconnus dans
les schémas actuels de premier niveau, de la visionneuse, de la relecture, des
profils, des bundles et des dépôts sont des erreurs. Si un fichier déclare une
version plus récente que celle que comprend ce build, Mjolnir récupère les
sections qu'il peut lire, mais traite le fichier comme étant en lecture seule.
`mj doctor` signale cet état ; mettez Mjolnir à jour avant de le modifier.

Les ID de profil, de bundle, de dépôt, de machine et d'environnement d'exécution
suivent tous la même règle : de 1 à 64 lettres ASCII, chiffres, `.`, `-` ou `_`.
Les ID `.` et `..` ne sont pas autorisés. Les ID sont les noms des tables TOML,
par exemple `work` dans `[profiles.work]`.

Les sessions sont créées explicitement via l'assistant Nouvelle session ou la
CLI/l'API. Ouvrir un espace de travail vide ne crée pas de session. Les anciens
paramètres `[startup]` sont ignorés et supprimés au prochain enregistrement de la
configuration.

## Options d'affichage avancées `[advanced]`

La table facultative `[advanced]` contrôle des détails utiles pour diagnostiquer
l'activité, sans changer la façon dont les sessions s'exécutent :

```toml
[advanced]
detailed_activity_clocks = false
session_order = "project"
# symbols = "ascii"
```

| Champ | Type TOML | Par défaut | Comportement |
| --- | --- | --- | --- |
| `detailed_activity_clocks` | booléen | `false` | Lorsqu'il est activé, les lignes de session normales et l'en-tête de la conversation affichent des chronomètres distincts pour le tour, l'étape et l'arrière-plan. |
| `session_order` | `"project"` ou `"priority"` | `"project"` | `project` regroupe les sessions sous un en-tête par projet, dans l'ordre de création. `priority` liste d'abord les sessions qui vous attendent (en attente, en échec, non lues, au travail, inactives), sans en-têtes de projet. |
| `tool_output` | `"grouped"` ou `"inline"` | `"grouped"` | Replier ensemble les appels terminés ou afficher les appels en ligne. |
| `tool_output_lines` | entier | `5` | Lignes de sortie en ligne, marqueur d'omission compris ; zéro masque la sortie. |
| `auto_afk_minutes` | entier | `0` | Minutes sans saisie de l'opérateur avant le passage en mode absent ; zéro le désactive. |
| `symbols` | `"unicode"` ou `"ascii"` | non défini | Glyphes avec lesquels le tableau de bord dessine les marques d'état, les bordures, les barres de graphique et les séparateurs. Non défini, il suit le terminal : ASCII lorsque `TERM` vaut `linux` ou que la locale (`LC_ALL`, `LC_CTYPE`, `LANG`) ne désigne aucun encodage UTF-8, Unicode sinon. |
| `implementation` | `"rust"` ou `"go"` | non défini | Reliquat de la v3.1.0, qui proposait le build Go à côté du build Rust ; laissez-le non défini. Mjolnir n'est publié que sous forme de build Go, et le passage depuis une installation Rust est à sens unique : le build Go met à niveau le stockage, et le build Rust ne peut plus l'ouvrir ensuite. `"go"` ne change rien, et `"rust"` est ignoré avec un avis qui l'indique. Paramètres n'affiche le champ que lorsque le fichier le définit déjà, afin qu'il puisse être effacé. |

L'écran Paramètres du terminal modifie ces paramètres sous **Avancé**. Les
chronomètres détaillés ne changent pas la façon dont les sessions s'exécutent :
l'état normal `Running` se poursuit pendant le tour d'origine et son travail en
arrière-plan.

## Touches `[keys]`

La table facultative `[keys]` réaffecte la touche préfixe et chaque commande
qu'elle pilote. Mjolnir suit le modèle de tmux, décrit dans
[Interface du terminal](/fr/terminal-surface/#touche-préfixe) : appuyez sur le
préfixe, relâchez-le, puis appuyez sur une seconde touche. Une modification ici
prend effet la prochaine fois que le démon recharge le fichier, en une seconde
environ. L'écran Paramètres du terminal expose le préfixe sous **Interface** ;
modifiez les raccourcis des commandes à la main.

```toml
[keys]
prefix = "ctrl+b"
new_session = "prefix+c"
refresh = ["prefix+shift+r", "f5"]
switch_workspace = "prefix+1..9"
pane_preset = ""
```

Chaque champ prend une chaîne de touche ou une liste de chaînes ; une liste
associe chacune de ses chaînes à la même commande. Une chaîne vide (`""`)
supprime un raccourci par défaut. La forme de plage `1..9`, éventuellement
précédée d'un modificateur comme `ctrl+1..9`, n'est acceptée que pour
`switch_workspace` ; elle se développe en neuf raccourcis, un par chiffre.

Une chaîne de touche se compose de jetons de modificateurs reliés par `+`,
suivis d'un nom de touche. Les modificateurs sont `ctrl`/`control`,
`alt`/`option`/`meta`, `shift` et `cmd`/`command`/`super`. Les noms de touches
comprennent `space`, `enter`/`return`, `esc`/`escape`, `tab`,
`backspace`/`bs`, `delete`, `insert`, `home`, `end`, `pageup`, `pagedown`, les
touches fléchées, `f1`–`f12`, des noms de ponctuation comme `slash`, `semicolon`
et `backtick`, ainsi que tout caractère isolé. Une lettre majuscule est lue comme
la lettre minuscule plus `shift`. Un raccourci qui ne doit se déclencher qu'après
la touche préfixe porte un marqueur `prefix+`, par exemple `prefix+shift+n` ; un
raccourci écrit sans ce marqueur se déclenche directement, sans préfixe.

Les raccourcis par défaut :

| Champ | Par défaut | Action |
| --- | --- | --- |
| `prefix` | `ctrl+b` | La touche préfixe elle-même |
| `help` | `prefix+?` | Ouvrir la palette de commandes (alias hérité) |
| `settings` | `prefix+s` | Ouvrir Paramètres |
| `detach` | `prefix+q` | Détacher ce terminal |
| `new_session` | `prefix+c` | Ouvrir l'assistant de création de session |
| `resume` | `prefix+g` | Ouvrir la boîte de dialogue des sessions sur toutes les sessions en cours, avec les listes de reprise, d'import et d'archive dans ses autres onglets |
| `workspace_manager` | `prefix+shift+n` | Ouvrir la gestion des espaces de travail |
| `focus_workspaces` | `prefix+w` | Placer le focus sur la ligne des onglets d'espaces de travail |
| `next_workspace` | `prefix+n` | Sélectionner l'espace de travail suivant |
| `previous_workspace` | `prefix+p` | Sélectionner l'espace de travail précédent |
| `switch_workspace` | `prefix+1..9` | Sélectionner un espace de travail par son numéro |
| `next_pane` | `prefix+tab` | Placer le focus sur le volet annexe suivant |
| `previous_pane` | `prefix+shift+tab` | Placer le focus sur le volet annexe précédent |
| `pane_size` | `prefix+shift+z` | Faire varier la taille du volet annexe actif |
| `pane_preset` | `prefix+b` | Basculer la disposition des volets du tableau de bord |
| `refresh` | `prefix+shift+r` | Actualiser la capacité des cibles et le quota des profils |
| `palette` | `prefix+:` | Ouvrir la palette de commandes |
| `cancel_operation` | `prefix+shift+c` | Annuler un lancement, une reprise ou un arrêt en cours |
| `mark_all_read` | `prefix+a` | Marquer comme lue l'activité non lue des sessions |
| `next_attention` | `prefix+o` | Aller à la session suivante qui vous attend |
| `previous_attention` | `prefix+shift+o` | Aller à la session précédente qui vous attend |
| `web_viewer` | `prefix+u` | Afficher l'adresse et le code d'accès de la visionneuse web |
| `rename_session` | `prefix+shift+t` | Renommer la session sélectionnée |
| `toggle_transcript_rendering` | `prefix+t` | Basculer la transcription entre rendu et texte brut |
| `toggle_dictation` | `prefix+m` | Démarrer ou arrêter la dictée |
| `changed_files` | `prefix+d` | Lister les fichiers modifiés de la session sélectionnée |
| `open_subagents` | `prefix+shift+a` | Afficher les sous-agents de la session sélectionnée |
| `session_actions` | `prefix+.` | Ouvrir le menu d'actions de la session sélectionnée (également `.` dans le volet Sessions) |
| `interrupt_turn` | `prefix+i` | Interrompre le tour en cours de la session sélectionnée (Esc dans la zone de saisie fait de même) |
| `rename_workspace` | `prefix+shift+w` | Renommer l'espace de travail actuel dans la boîte de dialogue des espaces de travail |
| `close_workspace` | `prefix+shift+d` | Fermer l'espace de travail actuel depuis la boîte de dialogue des espaces de travail |
| `suspend_session` | `prefix+shift+x` | Suspendre la session sélectionnée (après confirmation) |
| `restart_session` | non affecté | Redémarrer la session sélectionnée |
| `move_session` | non affecté | Déplacer la session sélectionnée vers une autre cible |
| `destroy_session` | non affecté | Supprimer la session sélectionnée |
| `container_settings` | non affecté | Modifier les paramètres du conteneur de la session sélectionnée |
| `manage_profiles` | non affecté | Ouvrir la gestion des profils |
| `manage_targets` | non affecté | Ouvrir la gestion des cibles |
| `manage_machines` | non affecté | Ouvrir la gestion des machines |
| `restart_daemon` | non affecté | Redémarrer le démon Mjolnir |
| `notice_log` | non affecté | Afficher les derniers avis signalés dans le pied de page |
| `change_go_setup` | non affecté | Modifier la configuration de démarrage rapide de `mj go` |
| `cycle_spinner` | non affecté | Passer au style d'indicateur d'activité suivant |

Les actions indiquées comme non affectées n'ont pas de touche par défaut, car
elles sont destructrices ou peu fréquentes : une touche pressée par erreur ne
devrait donc pas les déclencher. Utilisez plutôt la palette de commandes
(`prefix+:`), ou associez-leur une touche ici.

La zone principale affiche une seule vue à la fois (consultez [Priorité et la
vue de session](/fr/terminal-surface/#priorité-et-la-vue-de-session)) : les
commandes de volet de conversation de l'ancienne grille divisée sont donc
retirées. Leurs champs (`split_vertical`, `split_horizontal`, `close_pane`,
`focus_pane_left`, `focus_pane_down`, `focus_pane_up`, `focus_pane_right`,
`zoom`, `last_pane`, `resize_mode`, les quatre champs `swap_pane_*` et les
quatre champs `resize_pane_*`) sont toujours acceptés pour que les fichiers
existants se chargent ; leurs touches affichent seulement un avis indiquant que
la commande est retirée.

Le chargement de la configuration rejette une table `[keys]` invalide, comme
toute autre erreur de configuration, à une exception près : un raccourci
que vous écrivez remplace silencieusement un raccourci par défaut sur la même
touche, car réaffecter une commande à une touche qu'une autre commande utilise
par défaut est la façon normale de déplacer une touche.

- Le préfixe doit être une combinaison avec modificateur (comportant `ctrl`,
  `alt` ou `super`) ou une touche de fonction ; une lettre seule ou une
  combinaison avec `shift` uniquement est rejetée.
- Un raccourci direct (sans marqueur `prefix+`) sur un caractère imprimable sans
  modificateur est rejeté, car la zone de saisie lit cette touche comme du
  texte ; écrivez plutôt `"prefix+<key>"`.
- Un raccourci direct sur `ctrl+c` ou `ctrl+v` est rejeté : le tableau de bord
  et la zone de saisie les traitent déjà comme l'annulation et le collage.
- Un raccourci direct dont la touche est égale au préfixe est rejeté avec `the prefix
  key cannot also be a direct binding`, car cette touche arme déjà le préfixe et
  n'atteindrait jamais la commande.
- Un raccourci préfixé dont la touche est égale au préfixe lui-même est rejeté,
  car cette combinaison est réservée à l'envoi de la touche préfixe littérale
  (consultez [Interface du terminal](/fr/terminal-surface/#touche-préfixe)).
- Deux raccourcis écrits par l'utilisateur sur la même touche sont rejetés avec
  une erreur qui nomme les deux champs, par exemple `keys.pane_preset = "prefix+space": already bound
  by keys.help`.

Cette syntaxe de chaîne de touche correspond à la propre table `[keys]` de
[herdr](https://github.com/herdrdev/herdr), si bien qu'une ligne peut être
copiée telle quelle d'un fichier de configuration à l'autre.

## Notifications `[notify]`

La table facultative `[notify]` contrôle la façon dont le tableau de bord du
terminal signale une session que vous ne regardez pas lorsqu'elle pose une
question, échoue ou se termine avec une réponse que vous n'avez pas lue. La
session dont la conversation est à l'écran ne déclenche jamais de notification.

```toml
[notify]
mode = "terminal"
bell = true
delay_seconds = 2
title = true
```

| Champ | Type TOML | Par défaut | Comportement |
| --- | --- | --- | --- |
| `mode` | `"off"`, `"terminal"` ou `"system"` | `"terminal"` | `terminal` fait retentir la sonnerie du terminal, qui vous parvient via SSH et les multiplexeurs. `system` publie aussi une notification de bureau via `osascript` sous macOS, `notify-send` sous Linux ou une notification toast PowerShell sous Windows. `off` ne signale rien. |
| `bell` | booléen | `true` | Indique si chaque notification fait retentir la sonnerie du terminal. Désactivez-la avec `mode = "system"` pour des notifications de bureau silencieuses. |
| `delay_seconds` | entier | `2` | Durée pendant laquelle une session doit continuer à vous attendre avant d'être signalée, afin qu'une question à laquelle l'agent répond lui-même reste silencieuse. |
| `title` | booléen | `true` | Maintenir les compteurs dans le titre de la fenêtre du terminal, par exemple `mj · 2 waiting · 1 unread`, indépendamment de `mode`. |

L'écran Paramètres du terminal modifie ces paramètres sous **Notifications**.

Consultez [notifications](/fr/notifications/) pour la boîte de réception et les interfaces de remise.

## Visionneuse web `[phone]`

Le nom historique de la section reste `phone`, bien qu'elle contrôle la
visionneuse web.

```toml
[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true
# tls_cert = "/absolute/path/fullchain.pem"
# tls_key = "/absolute/path/private-key.pem"
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `enabled` | booléen | non | `true` | Démarre la visionneuse avec le démon. |
| `bind` | chaîne | non | `"127.0.0.1:3765"` ; une instance nommée utilise un port entre 38000 et 38999 | Doit pouvoir être analysée comme une adresse de socket numérique, port compris. |
| `tailscale_detect` | booléen | non | `true` | Autorise la découverte et le renouvellement automatiques d'un certificat `ts.net` de confiance. |
| `tls_cert` | chaîne de chemin | non | non défini | Chemin de la chaîne de certificats. Doit être associé à `tls_key`. |
| `tls_key` | chaîne de chemin | non | non défini | Chemin de la clé privée. Doit être associé à `tls_cert`. |

Une instance nommée (`MJ_INSTANCE=<name>` ou `mj --instance <name>`) qui ne
définit pas `bind` écoute sur `127.0.0.1`, sur un port compris entre 38000 et
38999 calculé à partir de son nom. Le port reste le même d'un redémarrage du
démon à l'autre, de sorte qu'un lien de connexion enregistré en favori continue
de fonctionner, et il n'entre pas en conflit avec le port 3765 de l'instance par
défaut. Si le port est malgré tout pris, par exemple par une autre instance
nommée dont le nom correspond au même port, la visionneuse signale le conflit et
donne la ligne `bind` exacte à ajouter sous `[phone]`. Les commandes `mj` qui
utilisent l'API HTTP, comme `mj sessions`, `mj prompt` et `mj message`, ont
besoin de l'écouteur de la visionneuse et échouent tant que le conflit n'est pas
résolu.

Un `bind` hors bouclage est rejeté sauf si les deux chemins TLS explicites sont
présents. Lorsque la détection de Tailscale réussit, Mjolnir peut annoncer un
écouteur sécurisé hors bouclage sans modifier le repli configuré sur
l'adresse de bouclage. Le TLS explicite l'emporte. Consultez
[Visionneuse web](/fr/web-viewer/) pour l'accès et la connexion.

## Gardien `[guardian]`

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `enabled` | booléen | non | `true` | Active ou désactive globalement le gardien d'autorisations de Mjolnir pour tous les profils. `false` vous envoie immédiatement les demandes en attente pour les relectures du démon et les nouvelles sessions, en remplaçant `mjolnir_guardian = true` défini par profil. |
| `local_classifier` | booléen | non | `true` | Exécute la première étape locale zero-shot Wolf Defender Jev ONNX, qui ne peut qu'approuver, avant de passer à la relecture par modèle utilitaire ou par ACP. `false` saute immédiatement l'étape 1 sans charger le modèle local. |
| `use_gpu` | booléen | non | `true` | Autorise le classifieur Wolf local à utiliser un fournisseur d'exécution GPU lorsqu'il est disponible (`false` garde l'inférence de l'étape 1 sur le CPU). Prend effet au prochain démarrage du serveur d'arrière-plan. |
| `gpu_device` | entier | non | périphérique par défaut | Ancien index du périphérique GPU pour le classifieur local. Effacez-le pour permettre la sélection automatique WebGPU ; DirectML utilise l’adaptateur par défaut. Prend effet au redémarrage du démon. |
| `container_permissions` | chaîne | non | `yolo` | Politique d'approbation des conteneurs nouvellement créés : `yolo` ou `guardian`. |

Sous Linux, `use_gpu` utilise WebGPU sans installation CUDA. Si le pilote graphique refuse tous les adaptateurs matériels mais propose Vulkan logiciel, WebGPU peut utiliser une émulation logicielle, correcte mais parfois plus lente que l’inférence sur CPU.

## Relecture automatique `[review]`

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "high"

[[review.reviewers]]
model = "gpt-6.1-sol"
effort = "medium"
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `brief_writer` | table | non | non défini | Rédacteur facultatif de note de relations : `enabled` (booléen, `false` par défaut), `model` (chaîne, obligatoire lorsqu'il est activé) et `effort` (chaîne facultative). |
| `reviewers` | tableau de tables | non | vide | Jusqu'à trois choix, chacun avec un `model` non vide et un `effort` facultatif. Chaque choix est servi par un profil activé qui propose ce modèle et cet effort. |

Une liste de relecteurs vide signifie qu'aucun relecteur n'est configuré. Appuyez sur **Configurer automatiquement** dans Paramètres → Relecture de code pour choisir des relecteurs parmi les modèles annoncés par les profils activés. La première combinaison disponible l'emporte : Terra en effort élevé plus Sol en effort moyen ; deux relecteurs Sonnet en effort élevé ; deux relecteurs DeepSeek Pro en effort élevé ; deux relecteurs Grok en effort élevé ; ou deux relecteurs Kimi en effort élevé. Les autres fournisseurs, dont Gemini, GLM et Muse, utilisent deux exemplaires de leur meilleur modèle complet annoncé en effort élevé. Lorsque Terra et Sol sont disponibles, les modèles Anthropic ne sont pas ajoutés. Au sein d'une famille, les modèles complets sont préférés aux variantes réduites comme Flash ou Mini, puis les offres par abonnement l'emportent sur les offres facturées à l'usage, puis les modèles proposés par davantage de profils activés, puis la version annoncée la plus récente. Si aucune correspondance n'existe, choisissez les relecteurs dans **Paramètres → Relecture de code**. Les relecteurs s'exécutent comme des sessions enfants masquées avec des conversations indépendantes. Consultez [Relecture de code](/fr/turn-review/).

La relecture avant push est disponible pour les sessions principales Claude Code, Codex, DSH, Antigravity et Kimi. Elles reçoivent `request_review` et un verrou de push ; les autres harness s'exécutent sans relecture et reçoivent un avis dans la transcription.

Les anciens paramètres `enabled`, `count`, `profile`, `model`, `effort` et `tier` restent lisibles. L'enregistrement écrit la nouvelle liste de relecteurs. Un ancien modèle explicite devient jusqu'à trois choix de relecteurs. Au démarrage du démon, une ancienne sélection Auto est mise à niveau une seule fois après la découverte des capacités et enregistrée sous forme de lignes de relecteurs choisis, ou sous forme de liste vide lorsqu'aucun modèle ne convient.

`mj new` et `mj import <harness>` acceptent `--review off|push` et l'option répétable `--reviewer MODEL[:EFFORT]` (jusqu'à trois fois). Un choix de relecteur au niveau de la session remplace `[review]` pour cette session et active la relecture, sauf si la session utilise `--review off`. `/review` démarre une relecture avant push du travail commité.

Dans le terminal, ces champs de relecture se modifient dans **Paramètres**, de
sorte qu'un seul Enregistrer ou Annuler s'applique à l'ensemble du brouillon de
configuration. Paramètres peut découvrir les choix de modèle et d'effort pris en
charge par le profil de relecture choisi, et filtre la liste des profils pour ne
garder que les profils de relecteur compatibles.

## Où s'exécute le démon `[daemon]`

Dans le terminal ou l'interface web, il s'agit de **Paramètres → Configuration →
Démon**. Enregistrer une modification déplace immédiatement le démon ; les
sessions en cours continuent.

```toml
[daemon]
runtime = "podman"
image = "ghcr.io/brokkai/mjolnir/daemon:latest"
mounts = ["/srv/projects"]
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `runtime` | chaîne | non | `"host"` | `"host"` exécute `mj daemon-run` comme processus sur cet ordinateur. `"podman"` ou `"docker"` l'exécute dans un conteneur de ce moteur ; `"ssh"` se connecte à un démon distant. Les environnements d'exécution de conteneurs nécessitent Linux ; ailleurs, le démon s'exécute sur l'hôte et l'indique. |
| `host` | chaîne | non | non défini | Destination OpenSSH pour l'environnement d'exécution `ssh`. |
| `instance` | chaîne | non | instance cliente choisie | Instance distante pour SSH. |
| `ssh_args` | tableau de chaînes | non | `[]` | Arguments OpenSSH supplémentaires. |
| `remote_command` | chaîne | non | `"mj"` | Exécutable présent dans le PATH du shell de connexion distant. |
| `image` | chaîne | non | l'image de démon de ce build | L'image du conteneur du démon. |
| `mounts` | tableau de chemins absolus | non | `[]` | Autres répertoires de l'hôte que le conteneur du démon voit au même chemin. |

Le démon dans le conteneur est le propre `mj` de l'image, construit dans l'image
à partir du même commit que votre `mj`. Mjolnir n'utilise une image que lorsque
son étiquette `org.brokk.mjolnir.revision` correspond à la révision de votre
build : l'`image` configurée ou, si aucune n'est configurée, l'image de démon de
ce build ou toute image locale portant cette étiquette. Les images des versions
publiées correspondent toujours à leur version. Pour un build de développement,
`scripts/build-daemon-image.sh docker` (ou `podman`) construit une image
correspondante à partir de la copie de travail. Sans elle, le démon s'exécute
sur cet ordinateur et en indique la raison.

Le conteneur du démon est un conteneur unique et durable par instance. Il
utilise les espaces de noms réseau et processus de cet ordinateur et s'exécute
sous votre propre utilisateur, de sorte que les clients joignent le démon à la
même adresse de bouclage et au même ID de processus qu'un démon sur l'hôte. Il
monte votre répertoire personnel, les répertoires de données et de paramètres de
Mjolnir, `/tmp` et votre répertoire d'exécution à leurs chemins sur l'hôte,
ainsi que `mounts`. Les sessions locales s'exécutent elles aussi dans le
conteneur, avec les outils et le worker de l'image, et continuent de fonctionner
lorsque le démon est remplacé. Les sessions en conteneur atteignent le moteur de
l'hôte via son socket : `/var/run/docker.sock` pour Docker, ou votre socket
Podman, que Mjolnir démarre avec `systemctl --user start podman.socket`
lorsqu'il n'est pas actif. Un changement d'image ou de montages donne un nouveau
conteneur. Le conteneur précédent est supprimé dès qu'aucune session ne s'y
exécute plus.

## Service Jev hébergé `[jev]`

```toml
[jev]
enabled = false
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `enabled` | booléen | non | `true` | `false` arrête toutes les requêtes au service Jev hébergé : classification des tours et récupération de quota. |
| `fastino_key` | chaîne ou référence d'environnement/de secret | non | non défini | Clé Fastino ; accepte les mêmes formes de valeur que les entrées d'environnement des profils. |

GLiDE (Fastino), via le proxy hébergé, classe les requêtes actuelles. Le verdict
de fin de tour utilise des éléments de preuve récents sur la conversation et
l'activité ; les autres classifieurs reçoivent les éléments propres à leur
tâche. [Limites de sécurité](/fr/security/#ce-qui-quitte-cette-machine-par-défaut)
liste exactement ce que chaque requête envoie et où.

Avec `enabled = false` :

- Les workers ne classent pas les tours. Un tour se termine lorsque le harness
  le termine. Un tour qui passe au repos pendant que l'agent attend une
  réponse reste **Au travail** jusqu'à ce que le harness signale la fin du tour,
  et, après une réponse, l'état de la session suit les propres rapports de
  tâches d'arrière-plan du harness.
- La récupération de quota ne s'exécute pas : une session arrêtée par une limite
  de quota n'est pas reprise après la réinitialisation.

Les workers lisent l'interrupteur à leur démarrage : une session en cours suit
donc la nouvelle valeur après sa prochaine reprise ou son prochain redémarrage.
Dans le terminal, l'interrupteur est
**Paramètres → Confidentialité → Jev (service hébergé)**.

## Événements GitHub `[github.watch]`

`enabled` est un booléen qui vaut `true` par défaut et contrôle la surveillance
GitHub indépendamment de `[jev]`. La surveillance abonne automatiquement les
sessions aux pull requests et aux issues qu'elles créent ou commentent, et
interroge régulièrement GitHub pour suivre l'activité ultérieure. Les
sous-agents workers attribuent leur activité à la session qui les possède.
L'ancienne clé `[mailbox] enabled` se charge toujours silencieusement ;
l'enregistrement écrit `[github.watch] enabled`.

`interval_seconds` contrôle l'intervalle d'interrogation, et `api_base` choisit
l'endpoint de l'API GitHub.

`mj new --no-github-events` empêche la surveillance GitHub d'enregistrer la
session comme destinataire des remises. Les sous-agents héritent de l'option.
C'est le seul effet de cette option.

La surveillance détecte les issues et pull requests créées, commentées ou relues
par les sessions de premier niveau et orchestratrices (et par les sous-agents
workers pour le compte de leur propriétaire), y compris dans des dépôts
extérieurs à la copie de travail de la session. Les éléments surveillés suivent
des curseurs indépendants de chronologie et de commentaires de relecture de pull
request, enregistrés par élément dans SQLite, en dédoublonnant les ID
d'événements répétés et en supprimant les propres actions d'une session. Les
avis incluent toujours le nom du dépôt.

Consultez [GitHub Watch](/fr/github-watch/) pour la remise des événements.

## Historique des sessions `[sessionwiki]`

[SessionWiki](https://github.com/jbellis/sessionwiki) est un outil distinct qui
indexe les sessions de code IA de nombreux outils dans un seul index SQLite en
texte intégral. Le démon écrit toujours les sessions de Mjolnir dans cet index
sous le nom d'outil `mjolnir`, et l'historique des sessions y effectue ses
recherches. Cette section choisit seulement si les anciennes sessions sont
archivées, car l'archivage est la seule partie qui supprime quelque chose.

```toml
[sessionwiki]
archive_after_days = 30
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `archive_after_days` | entier | non | non défini (conserver toutes les sessions) | Les sessions suspendues plus anciennes que ce nombre de jours sont supprimées de Mjolnir une fois que l'index de l'historique les a indexées. `0` est rejeté. |

Une clé `enabled` écrite par un build antérieur est toujours lue, puis ignorée ;
l'indexation n'est plus facultative.

Comme l'indexation est toujours active et que l'historique des sessions ne
cherche que dans l'index, la première mise à niveau vers ce build construit
l'index avant que Reprendre ne puisse faire l'objet d'une recherche.
La zone de recherche affiche **Indexation…** jusqu'à la fin de cette première
construction, ce qui peut prendre plusieurs minutes sur un grand corpus de
sessions d'autres outils. La liste et les onglets fonctionnent pendant tout ce
temps, et la zone s'ouvre d'elle-même lorsque la construction se termine.

L'index de l'historique utilise l'emplacement et le format par défaut de
SessionWiki. Il n'existe aucun paramètre de chemin de l'index ; définissez
`SESSIONWIKI_DATA` si vous le déplacez.
Un démon qui s'exécute avec un `MJ_DATA_DIR` surchargé indexe plutôt dans
`$MJ_DATA_DIR/sessionwiki`, de sorte qu'un démon de test ou de laboratoire
n'écrit jamais dans votre propre index. Chaque instance de Mjolnir n'indexe que
ses propres sessions, et toutes les instances partagent le même nom d'outil, si
bien qu'une seule recherche les couvre toutes.

Consultez [Historique des sessions](/fr/sessions/#historique-des-sessions)
pour ce que l'archivage supprime et conserve, et pour la règle selon laquelle
l'outil en ligne de commande `sessionwiki` doit correspondre à la version que
Mjolnir intègre.

## Sous-agents `[subagents]`

Une session Claude, Codex, DSH ou OpenCode peut utiliser l'outil `spawn_worker` de Mjolnir. Créer et Déplacer proposent
Natifs ou Mjolnir. Natifs utilise la délégation propre au harness. OpenCode reçoit les outils
sous les noms `mj-agents_spawn` et ainsi de suite, apprend la fin des enfants à la fin de son tour (il n'a
pas de réorientation en cours de tour), et perd son propre outil `subagent` sauf si le choix est Natifs. L'environnement
d'exécution de DSH a ses propres sous-agents : Mjolnir retire leurs plugins sauf si le
choix est Natifs, si bien qu'une session Mjolnir ou Aucun n'a pas de second arbre de délégation. Mjolnir a besoin d'un
choix simple (straightforward), configuré dans Paramètres → Sous-agents ou config.toml, ou d'une
surcharge de session. Le choix délicat (subtle) est facultatif, mais ne peut pas être configuré
sans le choix simple. Chaque catégorie contient une ou plusieurs paires `(model, effort)`
de rang égal (au plus un modèle par fournisseur, sauf pour l’oracle) :

```toml
[subagents]
max_concurrent = 8

[[subagents.primary]]
model = "your-claude-model"
effort = "high"

[[subagents.straightforward]]
model = "your-codex-model"
effort = "high"

[[subagents.subtle]]
model = "your-claude-model"
effort = "high"

[[subagents.oracle]]
model = "your-strongest-model"
effort = "high"
```

Lorsque `[[subagents.primary]]` est configuré, un simple `mj new` (sans
`--profile` ni `--model`) répartit automatiquement la charge entre les choix
principaux configurés. `[[subagents.oracle]]` est facultatif et indépendant des
autres catégories : il peut être défini sans le choix simple. Il désigne le
conseiller en lecture seule derrière l'outil `ask_oracle`, qui est automatiquement proposé à chaque session propriétaire d’un espace de
travail, quel que soit son choix de délégation. Il est aussi consulté pour un second avis lorsque la relecture
avant push se met en pause à un point d'étape. Les anciennes tables au singulier `[subagents.<category>]` se chargent toujours
comme des listes à un élément, et les clés supprimées `[subagents.yolo.*]` /
`use_same_on_all_targets` sont ignorées au chargement et omises à
l'enregistrement.

Chaque choix exige un modèle non vide. L'effort est facultatif et, lorsqu'il est
indiqué, doit être proposé par ce modèle ; un effort omis utilise la valeur par
défaut du harness. L'effort adaptatif n'est plus pris en charge. Chaque choix configuré doit être proposé par un profil activé pour que Mjolnir puisse être choisi. Les anciens paramètres de sous-agents
par profil sont ignorés et supprimés à l'enregistrement, sans migration vers les choix globaux.

Lorsque les deux types sont configurés, réglez le `task_type` de l'outil
`spawn_worker` sur `straightforward` pour un travail délimité avec un seul
chemin clair, comme localiser et cartographier du code, exécuter des commandes
exactes de build, de test ou de barrière, et de petites modifications
mécaniques. Choisissez `subtle` pour
une implémentation sur plusieurs fichiers, y compris à partir de conceptions
arrêtées, des opérations ou dépannages en plusieurs étapes, un diagnostic
ambigu, des choix de conception et un travail présentant un risque élevé de bugs
subtils. Choisissez selon la portée et les embranchements. Lorsque seul le type
simple est configuré, `spawn_worker` omet `task_type` et chaque enfant utilise ce
choix. Le parent délègue le travail délimité et se charge lui-même du travail
plus complexe. Mjolnir choisit le profil activé qui propose le modèle et
l'effort de ce type de tâche avec la plus grande marge de quota, rapportée à ses
heures de réinitialisation.
L'agent ne peut pas remplacer ce choix.
Les enfants ne peuvent pas déléguer. `mj new --subagents native|mjolnir|none`
vaut Mjolnir par défaut. Si la délégation Mjolnir n'est pas configurée ou est
indisponible, Créer signale un avis et utilise `native` là où c'est pris en
charge, ou `none` sur Antigravity.
Un `--subagents mjolnir` ou un `--orchestrators` explicite exige que la
délégation Mjolnir soit disponible. `mj move --subagents native|mjolnir|none`
conserve la politique enregistrée lorsqu'il est omis, y compris toute surcharge
de session.
`--subagent-straightforward M` et `--subagent-subtle M` remplacent
indépendamment le type de tâche correspondant et impliquent Mjolnir. Un type non
indiqué utilise son choix global, de sorte qu'une surcharge peut être combinée
avec un choix global. Chaque modèle et chaque effort facultatif doivent être
proposés par un profil activé. Chaque option d'effort exige l'option de modèle
correspondante ; `adaptive`, ainsi que la combinaison d'une surcharge avec
`native` ou `none`, sont rejetés. Un effort omis utilise la valeur par défaut du
harness. Les options retirées `--subagent-model` et `--subagent-effort` échouent
en indiquant d'utiliser les quatre options par type. `none` (CLI uniquement) ne
donne à une session aucun outil de délégation, quel que soit son harness.

Lorsque `[subagents].oracle` est configuré, toutes les sessions qui possèdent un espace de travail reçoivent automatiquement l'oracle en lecture seule, indépendamment de la politique de délégation. `--subagent-oracle M` remplace le modèle de l'oracle pour cette session ; `--subagent-oracle-effort E` est facultatif, nécessite le modèle et refuse `adaptive`.

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `primary` | table ou tableau de tables | non | vide | Choix de modèle et d'effort facultatif pour le lancement automatique principal et les orchestrateurs. |
| `straightforward` | table ou tableau de tables | non | vide | Choix de modèle et d'effort facultatif pour le travail simple. |
| `subtle` | table ou tableau de tables | non | vide | Choix de modèle et d'effort facultatif pour le travail délicat. |
| `oracle` | table ou tableau de tables | non | vide | Choix de modèle et d'effort facultatif pour l'oracle en lecture seule. |
| `oracle_mode` | chaîne | non | `"balance"` | `"balance"` choisit un oracle par session selon le quota restant ; `"pool"` envoie chaque question à tous les oracles configurés et retourne ensemble leurs réponses identifiées. |
| `max_concurrent` | entier | non | `8` | Entre `1` et `64` emplacements. Les workers actifs qui partagent un environnement sont comptés pour son propriétaire. Chaque orchestrateur actif doté de son propre environnement utilise un emplacement sous son parent, et ses workers sont comptés dans sa propre limite. Les workers actifs mais inactifs occupent un emplacement. Les [sous-agents en veille](/fr/sessions/#sous-agents-en-veille), les relecteurs et les oracles ne sont pas comptés. |

Un fichier de configuration écrit avant l'existence du choix par session peut
encore contenir une clé `enabled` ici. Elle est lue et ignorée, et un
enregistrement la supprime.

Mjolnir exécute chaque enfant avec le modèle et l'effort configurés sur un profil
activé qui prend en charge cette sélection. Les profils qui ont du quota en
réserve ont plus de chances d'être choisis. Chaque fenêtre de quota (par exemple
celle de 5 heures et la fenêtre hebdomadaire) est comparée à une consommation
régulière sur la fenêtre : 5 % restants trois minutes avant une réinitialisation
de 5 heures, c'est largement suffisant, alors que 5 % restants six jours avant
une réinitialisation hebdomadaire ne le sont pas. La fenêtre la plus en retard
décide. Une limite propre à un modèle, comme une limite hebdomadaire Fable, ne
compte que pour ce modèle. Un profil facturé à l'usage compte comme exactement
dans le rythme, de sorte qu'un abonnement qui a du quota en réserve passe en
premier. Un profil sans quota restant, puis un profil sans rapport de quota,
passent en dernier.
En cas d'égalité, le propre profil du parent l'emporte. `mj doctor` indique, pour chaque profil, d'où provient son quota
et que les sous-agents peuvent l'utiliser.

Un sous-agent termine sa tâche en rendant son compte rendu à la session qui l'a
démarré. Suspendre cette session arrête ses sous-agents et les supprime, sans
copie de récupération qui leur soit propre ; seule la session parente est
enregistrée. Mjolnir avertit lorsqu'un sous-agent n'a pas encore rendu son
compte rendu, car le travail qu'il n'y a pas consigné est perdu. La conversation
de chaque sous-agent arrêté reste consultable par recherche dans l'historique
des sessions (`mj sessions --session <id>`). Lorsque le parent
reprend, son agent est informé des sous-agents qui ont été arrêtés et de ceux
qui avaient rendu leur compte rendu, afin de pouvoir les relancer s'il a encore
besoin de leur travail. Consultez
[Sessions](/fr/sessions/#sous-agents-et-suspension).

## Profils `[profiles.<id>]`

Chaque profil désigne une installation ou un compte de harness sur le contrôleur :

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
# enabled = false
# context_window_bytes = 131072
# guardian_review_model = "newest-flash"
# models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]

[profiles.codex-work.environment]
# PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
# PROVIDER_SETTING = "value"
# PROVIDER_API_KEY = { from_secret = "PROVIDER_API_KEY" }
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `enabled` | booléen | non | `true` | Les profils désactivés restent configurés, mais ne peuvent pas être choisis pour un nouveau travail, la connexion, l'import, la relecture, le rapport de quota ni l'inférence par modèle utilitaire. Les sessions déjà en cours continuent. |
| `kind` | énumération de chaînes | oui | aucune | `codex`, `claude`, `kimi`, `grok`, `muse`, `open-code` (OpenCode), `dsh` ou `antigravity`. `deepseek`, le harness DeepSeek supprimé, fait échouer le chargement. Un profil dont le type est `mimo`, le harness MiMo Code supprimé, est ignoré avec un avertissement au chargement de la configuration et retiré du fichier au prochain enregistrement. |
| `home` | chaîne de chemin | oui | aucune | Répertoire personnel du harness côté contrôleur, non vide. Un chemin absolu est fortement recommandé. |
| `environment` | table de chaînes ou de références | non | vide | Environnement transmis aux commandes du harness et du profil. Chaque valeur est une chaîne, `{ from_env = "NAME" }` ou `{ from_secret = "NAME" }` ; consultez [Secrets](#secrets-secretstoml). Les clés ne peuvent pas être vides ni contenir `=`. Un profil Codex dont le `config.toml` désigne un fournisseur de modèles personnalisé avec `env_key` lit cette variable dans l'environnement avec lequel Mjolnir a démarré, sauf si elle est définie ici ; lorsqu'elle n'est définie à aucun de ces deux endroits, le profil ne peut pas démarrer, la configuration se charge tout de même, et `mj doctor` indique comment la fournir. Un profil DSH prend `DEEPSEEK_API_KEY` d'abord dans la clé enregistrée dans DSH (`.credentials.yaml` dans son répertoire personnel), puis dans l'environnement avec lequel Mjolnir a démarré, puis dans `.env` de son répertoire personnel, et seulement ensuite dans cette table. |
| `context_window_bytes` | entier | non | non défini (repli à `262144` octets) | Budget prudent en octets pour la compaction des transcriptions entre harness ; lorsqu'il est défini, il doit valoir au moins `32768`. |
| `guardian_review_model` | chaîne | non | non défini (`newest-flash`) | Modèle qui relit les actions remontées dans le mode gardien de Codex : `newest-flash`, `session` ou un slug du catalogue de modèles du fournisseur. Valide uniquement sur un profil Codex dont le `config.toml` désigne un fournisseur de modèles personnalisé. Consultez [Profils](/fr/profiles/#choisir-le-modèle-de-relecture-du-gardien). |
| `mjolnir_guardian` | booléen | non | `true` | Indique si le gardien de Mjolnir relit les demandes d'autorisation d'outil qui parviennent à Mjolnir avec les approbations configurées (lorsque `[guardian].enabled` vaut aussi `true`). Il utilise le classifieur local lorsqu'il est activé, puis un modèle utilitaire direct configuré, avec une relecture ACP sur le harness et le modèle de la session lorsqu'aucun modèle utilitaire n'est configuré. `false` envoie les demandes en attente au formulaire d'autorisation de la personne. Disponible sur chaque profil et s'applique aux nouvelles sessions. Consultez [Profils](/fr/profiles/#désactiver-le-gardien-de-mjolnir). |
| `codex_profile` | chaîne | non | non défini | Surcouche de profil Codex issue du répertoire personnel du profil. |
| `claude_permission_mode` | énumération de chaînes | non | `"auto"` | Mode d'autorisation de Claude : `auto`, `accept-edits` ou `manual` sur les cibles qui conservent les approbations. |
| `load_balancing_may_consume_credits` | booléen | non | `false` | Autoriser un profil d'abonnement épuisé à utiliser des crédits payants dans la répartition de charge. |
| `third_party_models` | booléen | non | `true` | Disponibilité des modèles tiers et du pool de quota d'Antigravity. |
| `aws` | table | non | non défini | Configuration du rôle Bedrock ; voir ci-dessous. |
| `models` | tableau de chaînes | non | vide (tout proposer) | Valeurs de modèle exactes, telles que `mj models --profile <id> --unrestricted` les liste, que Mjolnir propose depuis ce profil dans les sélecteurs de modèle des sessions, les choix de sous-agents, les emplacements de relecture et Configurer automatiquement. Le modèle actuel du profil est toujours proposé. Les modifications s'appliquent sans nouvelle découverte. `mj doctor` avertit lorsqu'un profil annonce plus de 50 modèles sans cette liste, ainsi que pour les entrées que le profil n'annonce pas. Consultez [Profils](/fr/profiles/#limiter-les-modèles-proposés-par-un-profil). |

La table facultative `[profiles.<id>.aws]` exige `role_arn` (chaîne). Elle accepte `session_policy` (chaîne JSON), `session_policy_arns` (tableau de chaînes, vide par défaut), `duration_seconds` (entier ; non défini, la valeur par défaut d'AWS s'applique) et `source_identity` (booléen, `false` par défaut). Sans politique, la politique de session Bedrock intégrée s'applique.

La variable de répertoire personnel du harness d'un profil ne peut pas figurer
dans `environment` ; définissez plutôt `home`. Ces variables sont `CODEX_HOME`,
`CLAUDE_CONFIG_DIR`, `KIMI_CODE_HOME`, `GROK_HOME`, `DSH_ACP_DATA_DIR` pour DSH,
et `XDG_CONFIG_HOME` pour Muse et OpenCode. Muse et
OpenCode réservent aussi `XDG_DATA_HOME` ; leurs répertoires personnels doivent
se terminer respectivement par `/muse` et `/opencode`. Un profil DSH ne peut pas
non plus définir `DSH_ACP_DSH_HOME` (l'état natif de DSH se trouve sous le
répertoire personnel du profil), `DSH_ACP_SYSTEM_PROMPT` (placez les
instructions dans `AGENTS.md`, dans le répertoire personnel du profil) ni
`DSH_ACP_PERMISSION_MODE` (le mode d'autorisation de la cible en décide) ; un
profil qui définit l'une d'elles ne se charge pas.
Les autres
paramètres de dsh-acp peuvent aller dans
`environment` : `DEEPSEEK_BASE_URL` (par défaut `https://api.deepseek.com`),
`DEEPSEEK_MODEL` (par défaut `deepseek-flash`) et `DSH_ACP_MODELS` (par défaut
`deepseek-flash,deepseek-v4-pro`).

Les profils ne choisissent pas les exécutables côté cible. Tous les workers
bare, y compris localhost, SSH et EC2, résolvent un harness à la version exacte
épinglée à partir de leur cache géré. Mjolnir y gère `@brokkai/dsh-acp@0.8.4` et
l'intègre dans les images de session ; un `dsh-acp` compatible présent dans le
`PATH` de la cible peut être réutilisé. DSH a besoin de Node.js 24.9 ou d'une
version plus récente, et Mjolnir fournit un Node.js 24.24.0 géré si nécessaire.
Les conteneurs utilisent le harness fourni par leur image ou le repli
d'installation documenté. La commande `mj login` invoque depuis `PATH` la
commande canonique du harness côté contrôleur.

Les profils n'acceptent ni `model` ni `reasoning_effort`. Utilisez `/model` et
`/effort` ou `/config` dans une session, ou configurez les valeurs par défaut
propres au harness dans son répertoire personnel. Par exemple, le modèle par
défaut d'un profil OpenCode et le routage du fournisseur OpenRouter vont dans
`opencode.json`, dans son répertoire personnel, que les sessions reçoivent sans
modification à l'exception de `permission`. Pour
les fichiers d'identifiants, les listes d'autorisation de préparation, les
skills, les quotas et les limitations des harness, consultez
[Profils et harness](/fr/profiles/).

## Serveurs MCP `[mcp]`

`[mcp.servers.<name>]` ajoute un serveur MCP stdio à chaque session que Mjolnir
démarre, en plus des propres serveurs `mj-agents`, `mj-memory`, `mj-review` et
`mj-util` de Mjolnir. Le nom est la façon dont chaque harness place les outils
du serveur dans un espace de noms : il ne peut donc utiliser que des lettres
ASCII, des chiffres, `-` et `_`, et ne peut pas être l'un de ces quatre noms
réservés.

```toml
[mcp.servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp.servers.linear]
command = "npx"
args = ["-y", "mcp-remote", "https://mcp.linear.app/mcp"]
env = { LINEAR_API_KEY = { from_secret = "LINEAR_API_KEY" } }
```

`command` est obligatoire et est résolu sur la cible de la session, et non sur
la machine qui modifie la configuration. `args` est facultatif. `env` accepte
les mêmes formes littérale, `{ from_env = "NAME" }` et `{ from_secret = "NAME" }`
qu'un environnement de profil (consultez [Secrets](#secrets-secretstoml)).

Le même serveur est fourni via ACP à Codex, DSH, OpenCode, Grok, Muse et
Antigravity, et écrit dans le `.claude.json` préparé ou le `mcp.json` de Kimi
pour ces deux harness. Les sous-agents et les enfants relecteurs le reçoivent,
car leurs lancements utilisent la même liste. Un serveur configuré n'appartient
pas à Mjolnir : Mjolnir n'ajoute pour lui aucune règle d'approbation ni
autorisation Antigravity, si bien que les demandes habituelles du harness
s'appliquent.

`mj mcp add`, `mj mcp list` et `mj mcp remove` modifient cette section. Les
nouvelles sessions reçoivent automatiquement un serveur ; une session en cours a
besoin de `mj restart <session>` et une session arrêtée de `mj resume <session>`.
Un serveur doit être installé sur la cible de la session : une session en
conteneur ou SSH ne voit pas une commande qui n'existe que sur l'hôte. Les
transports HTTP et SSE ne se configurent pas encore ici.

## Secrets `secrets.toml`

`config.toml` est copié dans les instances isolées, collé dans des rapports de
bug et lu par des agents qui diagnostiquent une configuration. Un identifiant
qui y est écrit en clair voyage avec lui. Tenez les identifiants à l'écart de ce
fichier en écrivant une référence au lieu d'une valeur dans n'importe quelle
table `environment` :

```toml
[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
GITHUB_TOKEN = { from_env = "GITHUB_TOKEN" }
```

| Forme | Valeur transmise au harness |
| --- | --- |
| `"text"` | Le texte tel qu'il est écrit. |
| `{ from_secret = "NAME" }` | L'entrée `NAME` du fichier `secrets.toml` situé à côté de ce `config.toml`. |
| `{ from_env = "NAME" }` | La variable `NAME` de l'environnement du processus qui lit la configuration : le démon pour les sessions, la CLI ou le TUI pour leurs propres commandes. Démarrez le démon avec la variable définie, ou utilisez `from_secret`. |

`secrets.toml` est une table plate de valeurs de type chaîne, dans le même
répertoire que `config.toml`, de sorte que chaque `--instance` a le sien et que
copier une configuration ne copie jamais de secret :

```toml
DEEPSEEK_API_KEY = "sk-..."
```

Rendez-le lisible par vous seul (`chmod 600 secrets.toml`). Les références sont
résolues à la lecture de la configuration. Une entrée qui désigne une variable
ou un secret manquant n'empêche pas la configuration de se charger : le profil
ou la cible qui la contient ne peut pas démarrer tant que la valeur n'existe
pas, ses sessions sont refusées avec mention de l'entrée et du fichier, et
`mj doctor` le signale. L'enregistrement d'un paramètre réécrit la référence
telle qu'elle a été écrite, jamais la valeur qu'elle représentait.
`mj doctor` avertit lorsqu'un `secrets.toml` est lisible par d'autres
utilisateurs, ainsi que pour toute valeur d'environnement écrite en clair sous
un nom qui évoque un identifiant, comme `*_API_KEY` ou `*_TOKEN`.

Une configuration qui utilise une référence nécessite un Mjolnir qui la
comprend ; un build plus ancien signale l'entrée comme étant d'un type invalide.
Les chaînes simples continuent de fonctionner partout.

## Jeton GitHub des sessions `[github]`

Utilisez `mj new --no-github-credentials` pour refuser l'authentification GitHub
à une session et à tous ses enfants Mjolnir, y compris les oracles et les
relecteurs. Le contenu de la requête de création de l'API et l'outil
`spawn_worker` des enfants acceptent `no_github_credentials: true`.
Un enfant peut aussi y renoncer individuellement ; il ne peut pas annuler le
refus de son parent. Ce choix est enregistré avec la session et survit au
redémarrage, à la reprise et à Déplacer.
`--no-github-events` contrôle indépendamment la remise par la surveillance.

Pour refuser par défaut les identifiants aux nouvelles sessions de cette instance :

```toml
[github]
session_credentials = false
```

Modifier cette valeur par défaut ne modifie pas les sessions existantes. Les
workers qui y ont renoncé ne reçoivent ni variable d'environnement de jeton
GitHub ni fichier de jeton, refusent les actualisations de jeton et utilisent
des configurations `gh` et Git distinctes, non authentifiées. Le nom et
l'adresse e-mail d'auteur Git restent disponibles. Les dépôts publics et les
données d'API publiques peuvent toujours être lus anonymement. Une cible bare
partage les fichiers lisibles du compte Unix ; ce paramètre n'isole pas le
système de fichiers et n'empêche pas l'utilisation délibérée d'autres
identifiants de ce compte. Un enfant partage aussi le système de fichiers de son
parent. Le démon peut tout de même authentifier son propre provisionnement de
dépôts sans transmettre l'identifiant au worker.


Définissez un fichier de jeton côté contrôleur pour donner aux sessions un PAT
GitHub dédié au lieu de la connexion de la CLI GitHub de l'hôte :

```toml
[github]
session_token_path = "~/.secrets/gh_agents_pat"
```

Le chemin doit être absolu ou commencer par `~/` ; il est lu sur l'hôte du
démon. Le fichier ne contient que le jeton, éventuellement suivi d'un saut de
ligne. Le jeton n'est jamais écrit dans la configuration ni dans les points de
contrôle. Un fichier configuré qui ne peut pas être lu ou validé signale une
erreur au lieu de se rabattre sur un identifiant plus large.

Cette surcharge l'emporte sur les jetons de session de la GitHub App et sur la
recherche de `GH_TOKEN`, `GITHUB_TOKEN` ou `gh auth token` de l'hôte. Elle
s'applique aux sessions bare locales, SSH, EC2, en conteneur local, en conteneur
distant et de sous-agent. Chaque démarrage, redémarrage et reprise lit le
contenu le plus récent du fichier. La synchronisation ordinaire des identifiants
peut aussi mettre à jour les sessions en cours, normalement en moins de 60
secondes. Les conteneurs continuent de recevoir l'identifiant choisi sous la
forme `GH_TOKEN` à leur création.
Supprimer le paramètre rétablit la sélection précédente d'identifiant de l'App
ou de l'hôte. La connexion de la CLI GitHub de l'hôte et les jetons d'App
explicites de `mj github-token` ne changent pas.

## GitHub App `[github.app]`

Une GitHub App facultative peut fournir des jetons d'installation pour les
dépôts de bundle privés sans placer de jeton utilisateur à longue durée de vie
dans l'environnement du démon. Le démon lit la clé privée PEM de l'App sur
l'hôte contrôleur. La clé et les jetons d'installation ne sont stockés ni dans
la base de données ni dans les points de contrôle des sessions. Sans cette
section, Mjolnir continue d'utiliser `GH_TOKEN`, `GITHUB_TOKEN` ou
`gh auth token` comme auparavant.

```toml
[github.app]
app_id = 1234
private_key_path = "/home/me/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

`app_id` est l'ID de la GitHub App, et `private_key_path` désigne sa clé privée
RSA PEM sur l'hôte contrôleur. La table facultative `installations` associe des
propriétaires GitHub (organisations ou utilisateurs), désignés par leur
identifiant de connexion, à des ID d'installation. Les propriétaires qui n'y
figurent pas sont découverts via l'API de GitHub et mis en cache par le démon.
L'ID d'installation se trouve sur la page des paramètres de l'App installée.

`session_permissions` et `token_permissions` sont des tables facultatives qui associent des noms d'autorisations GitHub à `"read"` ou `"write"`. Elles demandent l'octroi complet pour, respectivement, les jetons de session et `mj github-token` ; lorsqu'elles sont absentes, l'octroi complet de l'installation est utilisé.

Chaque session gérée ne peut utiliser que des dépôts d'une seule installation
d'App. Un bundle qui se résout en plusieurs installations est rejeté à la
création de la session. Les jetons d'App sont actualisés avant d'approcher de
leur expiration et sont remis aux sessions distantes ou en conteneur en cours
d'exécution lors de la synchronisation des identifiants. Les sessions bare
locales reçoivent aussi une actualisation périodique lorsque des identifiants de
session sont configurés.

Consultez [Identifiants de la GitHub App](/fr/github-app/) pour créer une App et
configurer ses autorisations sur les dépôts.

## Images publiées `[images]`

`repository` est une chaîne facultative désignant un espace de noms de registre. `bundles` est une table qui associe des ID de bundle à des tables de chaînes associant une plateforme à une référence d'image ; `mj image build` écrit ces affectations.

Les clés retirées `runtime` et `prefer` de `[quota]` sont acceptées et ignorées, puis supprimées à l'enregistrement. Consultez [utilisation et quota](/fr/usage-and-quota/).

## Bundles `[bundles.<id>]`

Un bundle est un ensemble non vide de dépôts. Le dépôt principal devient le
répertoire de travail de l'agent ; les autres dépôts sont des racines d'espace
de travail supplémentaires.

```toml
[bundles.bifrost-dev]
primary_repo = "app"
cpus = "16"
memory = "16g"

[bundles.product]
primary_repo = "app"

[[bundles.product.repositories]]
id = "app"
github = "acme/app"
destination = "app"

[[bundles.product.repositories]]
id = "shared"
local = "/home/me/src/shared"
destination = "shared"
```

Champs du bundle :

| Champ | Type TOML | Obligatoire | Validation et comportement |
| --- | --- | --- | --- |
| `primary_repo` | chaîne | oui | Doit correspondre exactement à l'`id` d'un dépôt de ce bundle. |
| `repositories` | tableau de tables | oui | Doit contenir au moins un dépôt. |
| `cpus` | chaîne | non | Non défini. Nombre de CPU par défaut des conteneurs pour les sessions de ce bundle, par exemple `"16"`. Définissez à la fois `cpus` et `memory`, ou aucun des deux. |
| `memory` | chaîne | non | Non défini. Mémoire par défaut des conteneurs pour les sessions de ce bundle, par exemple `"16g"`. Définissez à la fois `cpus` et `memory`, ou aucun des deux. |

Champs des dépôts :

| Champ | Type TOML | Obligatoire | Validation et comportement |
| --- | --- | --- | --- |
| `id` | chaîne | oui | ID valide et unique au sein du bundle. |
| `github` | chaîne | exactement une source | URL Git réseau ou forme abrégée GitHub ; ne peut pas être combiné avec `local`. |
| `local` | chaîne de chemin | exactement une source | Chemin Git absolu côté contrôleur, utilisé pour résoudre ses dépôts distants réseau ; ne peut pas être combiné avec `github`. |
| `destination` | chaîne de chemin | oui | Chemin relatif non vide sous l'espace de travail de la cible ; sans composant `.` ni `..`. |

La clé `github` accepte les URL HTTP(S), SSH, SSH de style scp et `git://` sur
n'importe quel hôte, ainsi que la forme abrégée GitHub `owner/repository`. Les
sources ne peuvent pas contenir d'espace ni commencer par `-`. Mjolnir supprime
les informations utilisateur HTTP avant l'enregistrement, conserve les noms
d'utilisateur SSH et utilise l'URL enregistrée pour le fetch et le push. Les
dépôts privés hors de GitHub n'ont pas encore de mécanisme d'identifiants dans les conteneurs. Un chemin `local` est examiné pour obtenir cette configuration ; ses
commits locaux, ses modifications indexées, ses modifications non indexées et
ses fichiers non suivis sont exclus d'un clone isolé. Les destinations des
dépôts ne peuvent pas être égales, ni ancêtres ou descendantes les unes des
autres.

Les bundles sont utilisés par les sessions en conteneur et EC2. Les nouvelles
sessions bare choisissent plutôt un répertoire existant : un répertoire bare
local peut être un simple dossier, tandis qu'un répertoire bare SSH doit être un
projet Git avec des commits. `git_ref` n'est plus accepté ; supprimez-le et
utilisez la branche par défaut du dépôt distant source. Consultez
[Espaces de travail et bundles](/fr/workspaces-bundles/) pour les dépôts
distants réseau, les clones isolés et la mémoire de projet.

## Machines `[machines.<id>]`

Une machine est un hôte sur lequel s'exécutent des sessions : cet ordinateur ou
un hôte SSH, y compris un hôte EC2 créé avec `mj ec2 create`. Elle détient les détails de connexion,
le répertoire d'espaces de travail distant qu'utilisent les environnements
d'exécution bare et le cache de compilation mbx que partagent tous les
environnements d'exécution qui s'y trouvent.

La machine `local` est cet ordinateur. Elle existe toujours : un fichier ne la
nomme donc que lorsqu'elle porte un paramètre qui lui est propre.

| Champ | Type TOML | Obligatoire | Par défaut | Valeurs acceptées |
| --- | --- | --- | --- | --- |
| `kind` | énumération de chaînes | oui | aucune | `local` ou `ssh`. Seul l'id `local` peut avoir `kind = "local"`. |

### `local`

```toml
[machines.local]
kind = "local"

[machines.local.build_cache]
max_size = "50GiB"
```

Le seul paramètre est le cache de compilation partagé décrit ci-dessous. Omettez
entièrement la table pour utiliser les valeurs par défaut propres à cette
machine.

### `ssh`

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
identity_file = "/home/me/.ssh/mjolnir"
extra_args = ["-o", "ServerAliveInterval=30"]
workspace_prefix = ".local/share/hel/workspaces"
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `host` | chaîne | oui | aucune | Hôte OpenSSH ou alias de configuration ; non vide et sans espace. |
| `user` | chaîne | non | non défini (valeur par défaut de SSH ou de sa configuration) | Ne peut pas être vide, contenir d'espace ni contenir `@`. |
| `identity_file` | chaîne de chemin | non | non défini (valeur par défaut de SSH ou de sa configuration) | Chemin de la clé privée transmis à SSH ; il n'est pas tenu d'être absolu. |
| `extra_args` | tableau de chaînes | non | vide | Arguments OpenSSH supplémentaires, transmis dans l'ordre. |
| `os` | chaîne | non | `"posix"` | `"windows"` désigne un hôte Windows dont le shell OpenSSH par défaut est `cmd.exe`. Seul un environnement d'exécution bare peut s'y exécuter, directement dans une copie de travail choisie (sans clone géré, verrou de relecture, bac à sable Git ni outils MCP de Mjolnir) ; tout autre type d'environnement d'exécution sur la machine est refusé. Les points de contrôle, la suspension, la reprise et Déplacer n'y sont pas encore pris en charge. |
| `workspace_prefix` | chaîne de chemin | non | `".local/share/hel/workspaces"` | Préfixe de chemin par session pour le cycle de vie et le nettoyage des environnements d'exécution bare sur cette machine. Il ne choisit ni ne déplace le projet Git distant. Peut être relatif au répertoire personnel ou absolu de façon sûre. |

`host` et `user` sont combinés sous la forme `user@host` ; ne placez que l'hôte
ou l'alias dans `host`. `workspace_prefix` ne peut pas être vide, `/`, `.`, un
simple `~`/`~/`, ni contenir `..`. Un `~/` en tête d'un chemin plus long est
interprété par rapport au répertoire personnel de connexion distant.

Deux machines ne peuvent pas décrire la même connexion SSH ; une machine
correspond à un hôte.

### Hôtes EC2 persistants

`mj ec2 create <instance-type> --zone <zone> --cpus <count> --memory-gib <GiB>` provisionne une machine SSH avec une
cible Podman. `mj ec2 list --region <region>` liste les hôtes et
`mj ec2 destroy <name> --region <region>` en supprime un. Les instances survivent aux sessions.
L'ancien type de machine `aws-ec2` n'est lu que pour les enregistrements
historiques et ne peut pas lancer de sessions. Consultez [AWS EC2](/fr/aws/)
pour les options de commande et de stockage.

Les sessions en cours publient des points de contrôle à chaud incrémentaux dans le stockage local `session-mirrors/` du démon lors de la connexion du worker, de la fin d'un tour, d'un changement de référence ou de commit Git, d'un avis d'interruption EC2 Spot et d'une suspension explicite. Le travail postérieur au dernier miroir publié peut encore être perdu si la cible disparaît.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contient les fichiers temporaires volumineux, les preuves et les reçus. Il est exclu de Git et des miroirs de points de contrôle du démon. Déplacer vers une autre machine le transfère directement ; Suspendre l'abandonne après confirmation de l'abandon de keep.

Sur les cibles EC2 Spot, `.mj/keep` est synchronisé avec S3 par défaut ; sur les autres cibles EC2, activez-le avec `keep_s3 = true` (le paramètre de la cible EC2 ; Automatique l’active sur Spot) ou `mj ec2 create --keep-s3`. Le bucket par défaut, `mj-keep-<account-id>-<region>`, est créé au besoin avec l'accès public bloqué, le chiffrement AES-256 par défaut, le versionnement désactivé et une règle d'annulation des uploads multipart incomplets après un jour. Remplacez-le avec `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]` ; utilisez `keep_bucket = "off"` ou `--keep-bucket off` pour désactiver la synchronisation, y compris sur Spot.

Le démon présigne des URL de courte durée avec ses identifiants AWS et les envoie par le relay SSH ; aucun rôle IAM d'instance n'est requis. Le worker envoie directement à S3 les fichiers modifiés à la connexion, à la fin d’un tour, lors d’un changement de référence ou de commit Git et lors d’un avis d’interruption Spot, en multipart au-delà de 16 MiB ; le démon termine les uploads multipart et supprime les clés retirées. Après la perte d'un hôte EC2, le remplacement automatique ou `mj resume` sur toute cible télécharge les fichiers enregistrés et vérifie leur SHA-256 avant de démarrer le worker. Si le téléchargement ou la vérification échoue, Reprendre s'arrête avant le démarrage du worker, empêchant un répertoire vide d'écraser S3. La barrière après perte Spot préserve le préfixe ; une suspension ou destruction volontaire, ou un déplacement vers une cible sans configuration keep S3 correspondante, supprime le préfixe de session et les uploads multipart incomplets.

### Cache de compilation `[machines.<id>.build_cache]`

Les sessions locales/SSH sans isolation sous Linux et les sessions Podman/Docker
partagent par défaut les caches de compilation natifs de Go, Gradle, Turbo, Nx
et Bazel. Mjolnir détecte les outils à partir des manifestes situés à la racine
de la copie de travail ; il n'adopte ni n'installe de système de build. Les
caches natifs ne nécessitent pas mbx. Définissez `enabled = false` pour
désactiver la configuration des caches par Mjolnir pour les nouvelles sessions
de la machine. Les conteneurs existants conservent leurs montages enregistrés
jusqu'à leur recréation.

Rust et C/C++ utilisent aussi le mbx 1.22.0 ou plus récent de la machine. Le mbx
des conteneurs nécessite un hôte Linux et un système de fichiers local avec
reflinks ; installez-le ou mettez-le à niveau depuis
**Paramètres › Configuration › Machines**. Les builds Rust sans isolation
conservent la configuration Cargo existante de l'hôte. Dans les projets C/C++,
des lanceurs privés `cmake`, `make`, `gmake` et `ninja` utilisent `mbx exec`, y
compris pour l'étape de configuration de CMake.
Pour les projets Autoconf, exécutez `mbx exec ./configure` afin que la
configuration enregistre les lanceurs de compilateur mis en cache avant
d'exécuter `make`.
Chaque session copie l'exécutable de l'hôte sous le nom `mbx` dans son propre
répertoire de worker, et le conteneur prend un snapshot de la configuration
mbx de l'hôte dans son propre répertoire de contrôle ; le montage du cache
partagé ne contient ni l'un ni l'autre. Mjolnir vérifie la copie dans le conteneur avant d'ajouter ses
lanceurs marqués Cargo et `mbx`. Les deux sont actualisés lorsque le worker de
la session est lancé, mis à niveau ou restauré, sans interrompre les processus
en cours.
Dans Paramètres, ouvrez **Machines → [machine] → Caches de compilation**, ou
recherchez **mbx**, **cache** ou **cache de compilation**. La ligne de la
machine affiche son état configuré et son budget total ; l'ouvrir résout les
valeurs par défaut réelles de l'hôte et signale toute limitation de
compatibilité. Consultez [Cibles conteneur](/fr/containers/)
pour les prérequis du cache.

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `enabled` | booléen | non | activé pour les outils et systèmes de fichiers locaux pris en charge | `false` exécute les sessions de cette machine sans le cache. |
| `tools_directory` | chaîne de chemin | non | `~/.cache/mjolnir/build` sur la machine | Chemin absolu sur un système de fichiers local pour Go, Gradle, Turbo et Bazel. Indépendant du répertoire et du budget de mbx. |
| `directory` | chaîne de chemin | non | le répertoire de cache natif de mbx de l'hôte | Doit être absolu. C'est un chemin sur cette machine, et non sur le contrôleur. Les nouvelles sessions utilisent le répertoire indiqué par le mbx natif ; un mbx absent ou trop ancien n'obtient pas de cache de repli. |
| `max_size` | chaîne | non | la configuration native de mbx de l'hôte | Une taille mbx comme `100GiB`. Configurez les limites sur la machine avec mbx. |

Go partage `GOCACHE` et ajoute `-trimpath` à `GOFLAGS`, ce qui rend les clés de
cache des paquets indépendantes des chemins des copies de travail. Les
surcharges d'environnement explicites, y compris `-trimpath=false`, l'emportent.
Gradle utilise un répertoire personnel utilisateur privé pour chaque copie de
travail et ne partage que les sorties des tâches. Les propriétés utilisateur et
les scripts d'initialisation existants sont préservés ; les paramètres de cache
du dépôt et `--no-build-cache` s'appliquent toujours.
Turbo utilise un `TURBO_CACHE_DIR` par projet. Les lanceurs Bazel/Bazelisk
ajoutent un fichier rc privé avec `build --disk_cache=...` ; les options
explicites de la ligne de commande l'emportent, et `--ignore_all_rc_files`
désactive aussi cette configuration.

Nx 23.2 ou plus récent gère le partage coordonné des artefacts et de la base de
données sous le `~/.nx` de l'hôte. Mjolnir monte ce répertoire réel sur
`HOME/.nx` dans le conteneur ; l'état propre à chaque copie de travail reste
privé. L'image standard utilise
`HOME=/home/hel` ; les images Docker personnalisées avec un autre répertoire
personnel doivent déclarer `HOME` dans l'environnement de leur cible. Les
surcharges de cache Nx existantes restent intactes et peuvent désactiver le
partage automatique de Nx. Les versions plus anciennes de Nx doivent être mises
à niveau pour partager entre des clones indépendants. Mjolnir ne désactive
jamais la validation du cache de Nx.

Ces caches réutilisent des sorties terminées. Chaque outil gère sa propre
rétention et son propre verrouillage ; les paramètres de taille et
de planificateur de mbx ne limitent pas les caches natifs. Les caches de tâches
exigent des entrées et sorties correctement déclarées dans le dépôt. Les
magasins de cache persistent lorsqu'une session est détruite. Les caches privés
de dépendances Gradle ne sont pas partagés entre conteneurs.

La table facultative `scheduler` contrôle le planificateur de compilateur partagé de mbx :

```toml
[machines.builder.build_cache.scheduler]
cpus = 8
memory = "24GiB"
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `scheduler.cpus` | entier | non | non défini (mbx utilise les CPU logiques qui lui sont visibles) | Doit être un entier positif. Définit le pool d'autorisations de compilation à l'échelle de la machine, partagé par tous les builds. |
| `scheduler.memory` | chaîne | non | non défini (mbx utilise 85 % de la mémoire détectée, dans la limite d'une contrainte cgroup Linux) | Une taille mbx comme `24GiB`, `24GB` ou `1.5GiB`, ou `none` pour désactiver la pondération par la mémoire. Il s'agit d'un budget d'admission partagé pour les compilations, et non d'un plafond de mémoire strict. |

mbx partage ce pool entre les builds indépendants de la machine. Le
travail du compilateur utilise des autorisations selon sa demande de mémoire
estimée, de sorte qu'une compilation peut utiliser plus d'une autorisation.
Configurez les valeurs du planificateur dans la configuration mbx de l'hôte ;
Mjolnir n'installe pas de mbx privé et ne crée pas de configuration de cache de
repli.

Une section dont aucun champ n'est défini équivaut à l'absence de section.

La version 14 supprime l'interrupteur global du cache de compilation. Les
configurations plus anciennes avec `[build_cache] enabled = false` se chargent
avec la mise en cache explicitement désactivée sur chaque machine locale et SSH
existante, y compris la machine implicite `local`. Cela préserve l'ancienne
surcharge globale même lorsqu'une machine demandait explicitement la mise en
cache. Le prochain enregistrement écrit ces paramètres de machine et supprime la
section globale. Les machines ajoutées ensuite utilisent la valeur par défaut
normale, activée.

#### Cache de compilation partagé sur Nitro

Les bacs à sable Nitro conservent un cache mbx local à l'invité. Définissez `remote = "s3://bucket/prefix"`
dans `[machines.<id>.build_cache]` pour lire le cache d'une CI de confiance. Le
paramètre facultatif `remote_region` vaut par défaut la région de l'hôte Nitro.
Les nouveaux hôtes peuvent utiliser
`mj ec2 create --runtime nitro --cpus <count> --memory-gib <GiB> --mbx-remote s3://bucket/prefix` avec l'option facultative
`--mbx-remote-region` pour créer ou réutiliser le profil d'instance et l'attacher.
Pour un hôte existant, utilisez `aws ec2 associate-iam-instance-profile` et
définissez les clés de configuration. Un rôle attaché manuellement a besoin à la
fois de `s3:GetObject` limité au préfixe du cache et de `s3:ListBucket` sans
condition sur le bucket du cache, afin que les objets manquants puissent être
distingués des échecs d'accès. Le proxy ne sert aucune requête de listage du
bucket. Utilisez `mj doctor`
pour vérifier le cache distant.

L'espace de noms vaut par défaut le `owner/repository` GitHub, en conservant la
casse de `github`. Définissez `mbx_namespace` sur un dépôt de bundle pour le
remplacer ou pour activer un dépôt sans source GitHub. L'espace de noms du dépôt
principal est la valeur par défaut de l'invité, ou le premier espace de noms
disponible si le dépôt principal n'en a pas. L'invité peut lire chaque espace de
noms de son bundle. Le
proxy utilise le rôle d'instance de l'hôte et ne sert que des lectures sur la
liaison privée entre l'invité et l'hôte. mbx avertit que ce saut en HTTP simple
ne protège pas le trafic contre la lecture ou la modification en transit.

N'accordez les écritures S3 qu'à la CI de confiance. Pour GitHub Actions,
n'exécutez le build d'amorçage que sur les push vers la branche par défaut
protégée et limitez la politique de confiance OIDC d'AWS au dépôt, à la
référence de branche et à `event_name:push` au moyen d'un sujet personnalisé.
L'environnement de CI utilise :

```yaml
env:
  MBX_REMOTE_URL: s3://bucket/prefix
  MBX_REMOTE_NAMESPACE: ${{ github.repository }}
```

Consultez [Cache de compilation partagé sur Nitro](/fr/project-environments/#cache-de-compilation-partagé-sur-nitro)
pour la configuration du job et de la confiance IAM.

## Environnements d'exécution `[targets.<id>]`

Un environnement d'exécution indique comment une session s'exécute sur une
machine : une copie de travail bare, Podman, Docker ou `container` d'Apple.
Chaque environnement d'exécution exige un `kind` et désigne la machine sur
laquelle il s'exécute ; `machine` vaut `local` par défaut et est omis du fichier
lorsqu'il vaut `local`.

| Champ | Type TOML | Obligatoire | Par défaut | Valeurs acceptées |
| --- | --- | --- | --- | --- |
| `kind` | énumération de chaînes | oui | aucune | `bare`, `podman`, `docker`, `apple-container` ou `nitro`. |
| `machine` | chaîne | non | `"local"` | L'id d'une entrée `[machines.<id>]`, ou `local`. |
| `enabled` | booléen | non | `true` | `false` garde l'environnement d'exécution configuré, mais hors de tous les sélecteurs ; le lancement, la reprise et le déplacement le refusent, et les sessions en cours continuent. N'est écrit que lorsqu'il vaut `false`. La détection n'ajoute jamais un type que sa machine a déjà configuré, activé ou non. |

Mjolnir vérifie ce qui est présent au démarrage du tableau de bord et chaque fois
que le sélecteur de nouvelle session ou de reprise s'ouvre : cet ordinateur
directement, et chaque machine SSH avec un seul appel SSH. Il ajoute chaque type
d'environnement d'exécution qu'une machine exécute nouvellement et retire des
sélecteurs tout environnement d'exécution qui a disparu, en le signalant sous la
liste. La version 19 a ajouté `enabled` ; les builds plus anciens refusent un
fichier en version 19.

`permissions` n'est valide que sur `bare` ; le définir sur un autre
environnement d'exécution est une erreur. Les paramètres du cache de compilation
ne sont valides que sur une machine ; les définir sur un environnement
d'exécution est une erreur.

### `bare`

```toml
[targets.localhost]
kind = "bare"
```

```toml
[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `permissions` | énumération de chaînes | non ; accepté uniquement sur une machine SSH | `"guardian"` | `guardian` préserve les approbations du harness ; `yolo` désactive les vérifications du bac à sable et les vérifications d'approbation. Muse s'exécute lui aussi sans vérification des autorisations avec `yolo`. Le définir sur `local`, où le harness conserve ses approbations configurées, est une erreur. |

L'assistant de nouvelle session demande un répertoire de projet absolu existant
sur la machine de l'environnement d'exécution. Un répertoire bare local peut
être un simple dossier et ne nécessite pas Git. Sur `local`, les harness pris en
charge conservent les approbations configurées, car il n'y a pas de périmètre de
conteneur ou d'instance ; le gardien de Muse est la relecture automatique de
muse-acp, consultez [Limitations des harness](/fr/profiles/#limites-des-harness).
Sur une machine SSH, l'assistant demande séparément un répertoire Git distant
absolu existant ; lorsque **Créer une copie de travail isolée** est cochée dans
le récapitulatif final,
la nouvelle copie de travail est créée sous l'arborescence `.mj/clones/` propre au dépôt. Pour les hôtes EC2, `mj ec2 create` configure un environnement d'exécution Podman persistant. Consultez
[SSH et SSH Podman](/fr/ssh/) et [AWS EC2](/fr/aws/).

La relecture a besoin d'une copie de travail Git avec des commits pour capturer
les modifications. Une session de répertoire local qui n'en a pas est créée avec
la relecture désactivée pour cette session, et `mj new` affiche un avis qui
l'indique ; `/review` explique qu'il ne peut pas capturer les modifications.
Git 2.39.5 ou une version plus récente est requis sur le contrôleur et sur les
cibles bare SSH. `mj doctor` vérifie les deux emplacements. La relecture avant
push ne peut pas relire un travail fusionné lorsque Git est plus ancien.

### Champs communs des conteneurs

`podman`, `docker`, `apple-container` et `nitro` acceptent les mêmes champs de conteneur.

| Champ | Type TOML | Obligatoire | Par défaut | Validation et comportement |
| --- | --- | --- | --- | --- |
| `image` | chaîne | non | l'image du projet ou `ghcr.io/brokkai/mjolnir/session-base:latest` | Une référence non vide épingle l'image de session. |
| `pull_policy` | énumération de chaînes | non | `"auto"` | `auto`, `always`, `newer`, `missing` ou `never`. |
| `platform` | chaîne | non | non défini (choix de l'environnement d'exécution) | Plateforme d'image comme `linux/amd64` ou `linux/arm64` ; elle détermine aussi l'architecture de worker requise lorsqu'elle est reconnaissable. |
| `cpus` | chaîne | non | non défini (pas de surcharge du modèle) | Valeur de CPU de l'environnement d'exécution, par exemple `"8"`. Une sélection par session peut la remplacer. Consultez l'ordre de priorité des tailles ci-dessous. |
| `memory` | chaîne | non | non défini (pas de surcharge du modèle) | Valeur de mémoire de l'environnement d'exécution, par exemple `"32g"`. Une sélection par session peut la remplacer. Consultez l'ordre de priorité des tailles ci-dessous. |
| `memory_hard_limit` | booléen | non | false sur Docker et Podman, true sur les conteneurs Apple et Nitro | Exiger un budget connu avec suffisamment de RAM pour démarrer un conteneur. Nitro utilise un pool de mémoire fixe et exige que ce paramètre reste activé. |
| `environment` | table de chaînes ou de références | non | vide | Environnement placé dans le conteneur de la cible. Les valeurs prennent les mêmes formes que celles d'un profil ; consultez [Secrets](#secrets-secretstoml). Les clés ne peuvent pas être vides ni contenir `=`. |
| `workspace_storage` | table | non | `{ kind = "podman-volume" }` | Podman accepte toutes les variantes. Docker et Apple container rejettent les variantes autres que celle par défaut. |

La taille du conteneur d'une session provient de la première de ces sources qui
s'applique : une taille donnée pour cette session (une option ou le sélecteur de
taille), les `cpus` et `memory` du bundle, les `cpus` et `memory` de la cible
ci-dessus, la dernière taille enregistrée pour l'hôte, puis 4 CPU et 8 GiB. Le
résultat est plafonné à ce que l'hôte signale.
Une taille de bundle ou de cible nécessite que les deux champs soient définis ;
une taille enregistrée pour l'hôte ne remplace jamais une taille écrite dans ce
fichier.

Le schéma vérifie que `image` n'est pas vide, mais laisse la syntaxe du CPU, de
la mémoire et de la plateforme à l'environnement d'exécution choisi. Une clé
qu'une table de cible n'utilise pas est ignorée, et le journal du démon la nomme
une fois. Les `environment` de profil et de cible sont différents : les valeurs
du profil configurent le harness et les commandes du profil, tandis que les
valeurs de la cible deviennent des variables d'environnement du conteneur.

Comportement des politiques de téléchargement :

- `auto` démarre à partir d'une image existante et ne la télécharge qu'en cas
  d'absence. Le démon actualise en arrière-plan les tags mobiles éligibles pour Podman, Docker et Apple container.
  Les tags versionnés, les références par digest et les images locales restent
  épinglés ou en cache.
  Apple container résout `auto` pendant le provisionnement.
- `always` et `newer` demandent une actualisation au lancement ; Docker traite
  `newer` comme `always`, car il n'a pas de mode distinct limité aux images plus
  récentes.
- `missing` ne télécharge que lorsqu'aucune copie locale n'existe.
- `never` exige une copie locale.

La table de stockage d'espace de travail de Podman peut s'écrire en ligne :

```toml
workspace_storage = { kind = "podman-volume" }
# workspace_storage = { kind = "container-layer" }
# workspace_storage = { kind = "host-helper", root = "/srv/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-workspace-helper"] }
```

Le `kind` de la table en ligne est une énumération de chaînes obligatoire :

| Valeur de `kind` | Champs supplémentaires et types TOML | Validation et comportement |
| --- | --- | --- |
| `podman-volume` | aucun | Par défaut ; un volume Podman nommé sert de support à `/workspace`. |
| `container-layer` | aucun | Stocke `/workspace` dans la couche jetable du conteneur. |
| `host-helper` | `root` (chaîne de chemin), `helper` (tableau de chaînes) | Les deux champs sont obligatoires. `root` doit être absolu. `helper` doit contenir au moins un argument non vide. L'utilitaire gère le cycle de vie du stockage sur l'hôte. |

Consultez [Cibles conteneur](/fr/containers/) et [Images personnalisées](/fr/custom-images/)
pour le comportement des environnements d'exécution.

### `podman`

```toml
[targets.podman]
kind = "podman"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"
workspace_storage = { kind = "podman-volume" }

[targets.podman.environment]
EXAMPLE = "value"
```

Tous les champs communs des conteneurs sont acceptés, et `workspace_storage`
prend en charge les trois variantes Podman. Une cible Podman locale exécute
Podman sans root sous Linux, y compris WSL2, et sous Windows natif par la connexion sans root d’une machine Podman. Sous macOS, utilisez Docker ou Apple
container. Sur une machine SSH Linux, le conteneur et tout volume d'espace de
travail se trouvent sur cet hôte, de sorte que les sources des répertoires
supplémentaires sont des chemins sur cet hôte plutôt que sur le contrôleur. Elle
exécute toujours le harness sans contrainte à l'intérieur du périmètre du
conteneur. Consultez [Podman](/fr/podman/) et [SSH et SSH Podman](/fr/ssh/).

```toml
[targets.remote-podman]
kind = "podman"
machine = "builder"
```

### `docker`

```toml
[targets.docker]
kind = "docker"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.docker.environment]
EXAMPLE = "value"
```

Tous les champs communs, sauf un `workspace_storage` autre que celui par
défaut, sont pris en charge, sur cette machine ou sur une machine SSH. Consultez
[Docker](/fr/docker/).

### `apple-container`

```toml
[targets.apple]
kind = "apple-container"
pull_policy = "auto"
platform = "linux/arm64"
cpus = "8"
memory = "32g"

[targets.apple.environment]
EXAMPLE = "value"
```

Tous les champs communs, sauf un `workspace_storage` autre que celui par
défaut, sont pris en charge. Avec `machine = "local"`, le conteneur s'exécute
sur ce Mac ; avec une machine `ssh`, il s'exécute sur ce Mac Apple silicon
distant, qui doit exécuter macOS 26 ou une version plus récente. Consultez
[Apple container](/fr/apple-container/).

### `nitro`

```toml
[machines.ec2]
kind = "ssh"
host = "ec2-host.example.com"

[targets.nitro]
kind = "nitro"
machine = "ec2"
cpus = "4"
memory = "8g"
```

Une session s'exécute dans sa propre microVM Firecracker (un AWS Nitro Sandbox)
sur un hôte EC2 joint via SSH ; `machine` doit désigner une machine `ssh`, et
`mj ec2 create --runtime nitro` écrit les deux tables. Tous les champs communs,
sauf un `workspace_storage` autre que celui par défaut, sont pris en charge,
mais un bac à sable ne peut ni attacher de répertoires de l'hôte ni partager le
cache de compilation mbx de l'hôte : une session qui les demande démarre sans
eux et l'indique. La RAM est une limite stricte, prélevée sur le pool de mémoire
que l'hôte a réservé au démarrage.

Construisez les images Nitro pour l'architecture de l'hôte. La session s'exécute
en tant que root dans l'invité. L'hôte télécharge les images avec crane en tant
que root. Pour un registre privé, connectez-vous avec
`ssh host sudo crane auth login <registry> -u <user> --password-stdin`, en remplaçant
l'hôte, le registre et les identifiants.

`mj ec2 create` préchauffe l'image de base ainsi que les images de bundle
affectées à la plateforme de l'hôte. Après une actualisation réussie, l'hôte
Nitro récupère les images obsolètes et conserve les disques utilisés par les
bacs à sable conservés et les remplacements de racine préparés.

### Fichiers écrits avant la version 12

Avant la version 12, une seule table `[targets.<id>]` fusionnait la machine et
l'environnement d'exécution, avec des types nommés `local-bare`, `local-podman`,
`local-docker`, `apple-container`, `ssh-bare`, `ssh-podman`, `ssh-docker` et
`aws-ec2`. Mjolnir lit toujours un tel fichier lorsque sa `version` vaut 11 ou
moins : il en déduit les machines, déplace le `build_cache` de chaque conteneur
vers la machine qui le possède et écrit la nouvelle forme au prochain
enregistrement. Un fichier qui indique
`version = 12` ou une version ultérieure doit utiliser les nouveaux types ; un
ancien type est refusé avec l'orthographe à écrire à la place.

## Exemple compact complet

Cet exemple contient les sections dont la plupart des installations ont besoin.
Ajoutez d'autres types de machines et d'environnements d'exécution à partir des
exemples ci-dessus plutôt que de mélanger des champs entre variantes.

```toml
version = 25

[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true

[[review.reviewers]]
model = "claude-haiku-4.5"
effort = "high"

[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex"

[profiles.claude-review]
kind = "claude"
home = "/home/me/.claude"

[bundles.product]
primary_repo = "product"

[[bundles.product.repositories]]
id = "product"
github = "acme/product"
destination = "product"

[machines.local.build_cache]
max_size = "100GiB"

[targets.localhost]
kind = "bare"

[targets.podman]
kind = "podman"
pull_policy = "auto"
```

## Surcharges de processus et de chemins

Ces variables affectent le contrôleur en cours d'exécution ou ses processus
compagnons. Définissez-les dans l'environnement qui démarre le démon, puis
exécutez `mj daemon restart`.

| Variable | Rôle |
| --- | --- |
| `MJ_CONFIG_DIR` | Répertoire contenant `config.toml`. |
| `MJ_DATA_DIR` | Répertoire contenant le stockage SQLite, les archives de récupération, les journaux, l'état de la visionneuse, les diagnostics et la mémoire des projets. |
| `MJ_WORKER_BINARY` | Binaire de worker exact ; surcharge de worker la plus prioritaire, qui doit désigner un fichier. |
| `MJ_WORKER_DIR` | Répertoire contenant des workers Linux portables nommés selon leur architecture. |
| `MJ_WORKER_URL` | Modèle d'URL de worker de repli ; `{target}` se développe en triplet de cible. Nécessite `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Empreinte hexadécimale de 64 caractères obligatoire pour `MJ_WORKER_URL`. |
| `MJ_VOICE_WORKER` | Chemin de l'utilitaire de dictée local. |
| `MJ_INSTANCE` | Nom de l'instance ; même effet que `--instance`. |
| `MJ_SSH_CONTROL_MASTER` | Définissez-la à `0` pour désactiver le partage de connexion SSH (ControlMaster) à des fins de diagnostic. Mjolnir apprend du refus du serveur combien de sessions chaque connexion partagée peut transporter et n'a pas de paramètre pour cela ; consultez le [guide SSH](/fr/ssh/#partager-les-connexions-par-hôte). |
| `MJ_DEV_RESTART_STALE_DAEMON` | Lorsqu'elle est définie, quelle que soit sa valeur, un client redémarre un démon en cours d'exécution dont l'exécutable a été remplacé, ou dont les workers de développement ont changé, depuis son démarrage, sauf si le build du démon est plus récent que celui du client. Pour les copies de travail de développement. |
| `MJ_TURN_STALL_TIMEOUT_MS` | Millisecondes de silence du harness, sans appel d'outil ouvert, après lesquelles le worker termine le tour avec la raison `harness_inactive`. Désactivée sauf si elle est définie à une valeur positive. |
| `MJ_TURN_TOOL_STALL_TIMEOUT_MS` | Millisecondes pendant lesquelles un appel d'outil peut s'exécuter avant que le worker ne termine le tour de la même façon. Désactivée sauf si elle est définie à une valeur positive. |
| `MJ_GITHUB_CLI_BIN` | Chemin ou nom de commande de la CLI GitHub utilisée pour lire les jetons. |
| `RUST_LOG` | Filtre de traçage et de journalisation pour les processus Mjolnir. |
| `GH_TOKEN`, `GITHUB_TOKEN` | Source du jeton GitHub, vérifiée dans cet ordre avant `gh auth token`, pour les clones privés et la synchronisation des sessions actives non locales lorsqu'aucune surcharge de jeton de session ni App n'est configurée. |
| `GIT_SSH_COMMAND` | Remplace la commande SSH non interactive de Mjolnir pour le Git qu'exécute le démon afin d'atteindre un dépôt distant : le cache de clones, les vérifications de base des points de contrôle, les vérifications d'arbre de travail géré et de publication sur cet ordinateur, et la lecture de sa source par un Déplacer. Le Git qui s'exécute sur une cible suit les paramètres SSH propres à cette cible. |

La recherche du worker vérifie `MJ_WORKER_BINARY`, `MJ_WORKER_DIR`, les workers
empaquetés ou voisins, le compagnon natif `mj-worker` pour un environnement
d'exécution bare sur cette machine, et enfin le repli vérifié par URL.
Le programme d'installation des versions publiées fournit déjà les deux architectures de
worker Linux portables prises en charge.

Les variables de répertoire personnel des harness influencent la découverte
automatique au premier lancement et **Détecter les profils** dans Paramètres.
Les profils existants conservent leurs répertoires personnels configurés :

| Harness | Variable de découverte | Répertoire personnel conventionnel |
| --- | --- | --- |
| Codex | `CODEX_HOME` | `~/.codex` |
| Claude Code | `CLAUDE_CONFIG_DIR` | `~/.claude` |
| Kimi Code | `KIMI_CODE_HOME` | `~/.kimi-code` |
| Grok Build | `GROK_HOME` | `~/.grok` |
| Muse Code | `XDG_CONFIG_HOME` (parent du répertoire personnel) | `~/.config/muse` |
| OpenCode | `XDG_CONFIG_HOME` (parent du répertoire personnel) | `~/.config/opencode` |
| DSH | `DSH_ACP_DATA_DIR` | `~/.dsh` |

Le programme d'installation des versions publiées accepte séparément `MJOLNIR_INSTALL_DIR`
(préféré à `INSTALL_DIR`), `MJOLNIR_GITHUB_OWNER`, `MJOLNIR_VERSION`,
`GITHUB_TOKEN` et `PROFILE`. Consultez [Installer Mjolnir](/fr/install/).

## Données absentes de `config.toml`

Le répertoire de données de la plateforme, ou `MJ_DATA_DIR`, contient l'état opérationnel :

- `mj.sqlite3` pour les sessions, les espaces de travail, les brouillons, les
  frontières de lecture, les choix de ressources mémorisés et l'historique des
  prompts ;
- `sessions/` pour les archives de récupération ;
- `projects/<project-key>/memory/` pour la mémoire de projet canonique ;
- `logs/` et `daemon.log` pour les journaux ;
- `daemon.json` pour la découverte du démon ;
- `api-token`, `phone-cookie-key` et `phone-cookie-revocations.json` pour les
  identifiants de l'API et de la visionneuse et les enregistrements de
  déconnexion ; et
- `diagnostics/` pour les rapports de diagnostic.

Les répliques de session se synchronisent avec la mémoire de projet canonique
aux points de contrôle au moyen d'une fusion à trois voies ligne par ligne,
suppressions comprises. Si des sessions modifient les mêmes lignes, un modèle
utilitaire disponible les fusionne ; sinon, la session en cours de fusion
l'emporte. Mjolnir ne crée pas de dossier de conflits.

Claude Code utilise la mémoire de projet native. Les autres harness lisent et
écrivent directement leur réplique de session avec leurs propres outils de
fichiers ; le contexte de démarrage leur donne son chemin et décrit la
convention d'index `MEMORY.md`.

Ne modifiez pas à la main la base de données ni les fichiers du démon. Utilisez
le TUI, la visionneuse et les commandes de la [référence de la CLI](/fr/cli-reference/).
Consultez [Durabilité et récupération](/fr/durability/) avant de déplacer ou de
supprimer des archives de session.

## Télémétrie `[telemetry]`

```toml
[telemetry]
enabled = false
```

La collecte des rapports d’erreurs est désactivée par défaut. Les changements prennent effet au redémarrage du démon. `DO_NOT_TRACK` et `CI` peuvent aussi désactiver la collecte.
