# Translating Mjolnir's interface

Read this before adding or changing an entry in `go/internal/l10n/catalogs/`. The mechanism is described in `.agents/plans/interface-languages.md`.

## Rules for every language

Translate meaning, not words. A label names an action the way a native speaker's own software would; a description says what happens. Prefer the short, plain word. Footer words (the lowercase one-word entries such as `send`, `palette`, `refresh`) print after a key in a crowded footer, so keep each to one short lowercase word.

Keep these exactly as the English has them:

- Formatting directives (`%s`, `%d`). When the translation must reorder them, number them: `%[2]s de %[1]s`.
- Leading and trailing spaces and the mark that ends the message (`…`, `.`, none). ` · %d of %d working` starts with a space and a middle dot in every language.
- Key names and key letters: `Esc`, `Enter`, `Tab`, `Shift-Tab`, `Space` as a key, `Ctrl`, `Alt`, and single letters a person presses (`a/b/w/i/d`).
- Things a person types or that name something in a file: command names, flags, slash commands, configuration keys in backquotes such as `[keys]`, identifiers.
- Product and proper names: Mjolnir, Codex, Claude Code, GitHub, SSH, EC2, CPU, GiB, API, Markdown.
- The glyphs `·`, `—`, `⋯`, `&`.

Sentence fragments that begin with a lowercase letter (`an operation is in progress`, `this session has no sub-agents`) are reasons the interface places after a colon or capitalises itself. Translate them as fragments that also begin lowercase and take no final period.

Labels use sentence case in every language here: only the first word and proper nouns are capitalised, whatever the English does (`Go to Session` is `Aller à la session`). Names of Mjolnir's own views are capitalised as names: Priority, Sessions, Targets, Profiles, Settings, Decisions, Activity.

A counted message has one form per plural category of the language. French uses `one` for 0 and 1; Spanish and Portuguese use `one` for 1. All three take `other` for the rest.

## Terms

| English | Français | Español | Português (Brasil) |
|---|---|---|---|
| session | session | sesión | sessão |
| workspace | espace de travail | espacio de trabajo | espaço de trabalho |
| pane | volet | panel | painel |
| target (where a session runs) | cible | destino | destino |
| runtime (the engine or directory a target runs in) | environnement d'exécution | entorno de ejecución | ambiente de execução |
| machine | machine | máquina | máquina |
| profile (an agent account) | profil | perfil | perfil |
| sub-agent | sous-agent | subagente | subagente |
| agent | agent | agente | agente |
| harness | harness | harness | harness |
| daemon | démon | daemon | daemon |
| container | conteneur | contenedor | contêiner |
| image (container image) | image | imagen | imagem |
| mount | montage | montaje | montagem |
| build cache | cache de compilation | caché de compilación | cache de compilação |
| checkout (the session's copy of the code) | copie de travail | copia de trabajo | cópia de trabalho |
| worktree (Git) | arbre de travail | árbol de trabajo | árvore de trabalho |
| clone | clone | clon | clone |
| branch | branche | rama | branch |
| upstream | amont | upstream | upstream |
| turn (one exchange with the agent) | tour | turno | turno |
| conversation | conversation | conversación | conversa |
| composer (where a person types) | zone de saisie | cuadro de redacción | caixa de mensagem |
| transcript | transcription | transcripción | transcrição |
| command palette | palette de commandes | paleta de comandos | paleta de comandos |
| notification | notification | notificación | notificação |
| card (a notification card) | carte | tarjeta | cartão |
| Decision Card | carte de décision | tarjeta de decisión | cartão de decisão |
| Priority (the view) | Priorité | Prioridad | Prioridade |
| quota | quota | cuota | cota |
| quota pool | pool de quota | grupo de cuota | pool de cota |
| recovery copy | copie de récupération | copia de recuperación | cópia de recuperação |
| settings | paramètres | configuración | configurações |
| spinner (activity animation) | indicateur d'activité | indicador de actividad | indicador de atividade |
| dictation | dictée | dictado | ditado |
| web viewer | visionneuse web | visor web | visualizador web |
| operator (the person) | opérateur | operador | operador |
| AFK / away | absent | ausente | ausente |
| to suspend | suspendre | suspender | suspender |
| to resume | reprendre | reanudar | retomar |
| to destroy | détruire | destruir | destruir |
| to detach | détacher | desconectar | desconectar |
| to dismiss (a notification) | fermer | descartar | dispensar |
| to ignore | ignorer | ignorar | ignorar |
| to interrupt | interrompre | interrumpir | interromper |
| to restart | redémarrer | reiniciar | reiniciar |
| to rename | renommer | renombrar | renomear |
| to fold / expand | replier / déplier | plegar / desplegar | recolher / expandir |
| to split (a pane) | diviser | dividir | dividir |
| to zoom (a pane) | agrandir | ampliar | ampliar |
| to swap | échanger | intercambiar | trocar |
| to pin | épingler | fijar | fixar |
| to refresh | actualiser | actualizar | atualizar |
| unread | non lu | no leído | não lido |
| straightforward / subtle (sub-agent task kinds) | simple / délicat | sencillo / sutil | simples / sutil |

## French

Labels and descriptions are infinitives (`Ouvrir la session`, `Renommer l'espace de travail actif.`). Address the person as `vous`. Put a space before `:`, `;`, `?` and `!`, and write quotations in `« »` with inner spaces. Use the typographic apostrophe only if the English message does; otherwise `'`.

## Spanish

Labels and descriptions are infinitives (`Abrir la sesión`). Address the person as `tú` where a sentence must address someone. Use neutral international Spanish. Questions and exclamations open with `¿` and `¡`.

## Portuguese (Brazil)

Labels and descriptions are infinitives (`Abrir a sessão`). Address the person as `você`. Use Brazilian spelling and vocabulary (`contêiner`, `arquivo`, `tela`).
