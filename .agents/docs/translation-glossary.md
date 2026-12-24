# Translating Mjolnir's interface

Read this before adding or changing an entry in `go/internal/l10n/catalogs/` or `web/src/l10n/catalogs/`. The mechanism is described in `.agents/plans/interface-languages.md`. A message both catalogs hold (a view's name, `Usage Dashboard`) reads the same in both. The documentation site follows the same terms and rules; how to translate one of its pages is in `.agents/docs/docs-translation.md`.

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

Footer and hint words are infinitives in every language (`Esc fermer`, `Tab changer de champ`). Where a hint styles its first word as the key, the key stays outside the translated text so it keeps its highlight.

Numbers in prose use the language's own separators: French `3 000` and `17,6 %`, Spanish `3000` (`30 000` from five digits) and `17,6 %`, Brazilian Portuguese `3.000` and `17,6%`; an amount of money keeps the dollar sign before the number with the language's decimal mark (`$0,20`). Numbers inside code, commands, configuration values and quoted output stay exactly as written.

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
| raw checkout (a session's copy on the host, without isolation) | copie de travail sans isolation | copia de trabajo sin aislamiento | cópia de trabalho sem isolamento |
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
| parked (idle session, processes stopped) | en veille | en reposo | em repouso |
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
| to refresh (read the current data again) | actualiser | refrescar | atualizar |
| unread | non lu | no leído | não lido |
| straightforward / subtle (sub-agent task kinds) | simple / délicat | sencillo / sutil | simples / sutil |
| control plane | plan de contrôle | plano de control | plano de controle |
| coding agent | agent de code | agente de código | agente de código |
| dashboard | tableau de bord | tablero | dashboard |
| terminal | terminal (le) | terminal (el) | terminal (o) |
| wizard | assistant | asistente | assistente |
| prompt (what a person sends the agent) | prompt | prompt | prompt |
| Web UI | interface web | interfaz web | interface web |
| project | projet | proyecto | projeto |
| bundle (a named set of repositories) | bundle | bundle | bundle |
| repository | dépôt | repositorio | repositório |
| host | hôte | host | host |
| bare (the runtime) | bare | bare | bare |
| checkpoint | point de contrôle | punto de control | ponto de controle |
| recovery archive | archive de récupération | archivo de recuperación | arquivo de recuperação |
| credentials | identifiants | credenciales | credenciais |
| guardian (the Mjolnir guardian) | gardien | guardián | guardião |
| commit / push (Git) | commit / push | commit / push | commit / push |
| uncommitted / unpushed | non commité / sans push | sin commit / sin push | sem commit / sem push |
| remote (Git) | dépôt distant | remoto | remoto |
| raw target (runs on the host, without a container) | cible sans isolation | destino sin aislamiento | destino sem isolamento |
| unconstrained / configured approvals (execution policies) | sans contrainte / approbations configurées | sin restricciones / aprobaciones configuradas | sem restrições / aprovações configuradas |
| managed (target, agent, setup) | géré | gestionado | gerenciado |
| disposable | jetable | desechable | descartável |
| to provision | provisionner | aprovisionar | provisionar |
| worker (session worker, `mj-worker`) | worker | worker | worker |
| handoff (summary given to the next harness) | note de passation | traspaso | resumo de transição |
| boundary (execution, session) | périmètre | límite | limite |
| surface (terminal, web) | interface | interfaz | interface |
| home directory (an agent's home) | répertoire personnel | directorio personal | diretório home |
| smoke test | test de fumée | prueba de humo | teste de fumaça |
| flag (command line) | option | opción | flag |
| SSH destination (`user@host`) | destination SSH | dirección SSH | endereço SSH |

## More terms

Settled on 2026-12-10 from the choices the first translators made, so every page and screen uses one word. Where two translators disagreed, this table decides, and pages that used the other word are corrected. Labels the interface shows follow the interface catalog (`go/internal/l10n/catalogs`, `web/src/l10n/catalogs`); the docs quote them as the catalog has them.

| English | Français | Español | Português (Brasil) |
|---|---|---|---|
| move (the Move operation, noun) / to move | déplacement / déplacer | traslado / mover | movimentação / mover |
| handback (a sub-agent's final report) / to hand back | compte rendu / rendre son compte rendu | informe de devolución / devolver su informe | relatório de devolução / entregar o relatório |
| parked (sub-agent) | en veille | en reposo | em repouso |
| quiet (no activity; also the web sidebar's session group) | au repos | sin actividad | inativo (the group: *Inativas*) |
| parent (session, agent) | parent(e) | principal | principal |
| queued | en file d'attente | en cola | na fila |
| to steer (a running turn) / steering | réorienter / réorientation | redirigir / redirección | redirecionar / redirecionamento |
| Skip (a button, including a notification card's: leave this one for now) | Passer | Omitir | Pular (never *Ignorar*, which is Ignore) |
| Quick reply | réponse rapide | respuesta rápida | resposta rápida |
| mailbox (event) | boîte aux lettres | buzón | caixa de correio |
| attachment (a file or image attached to a message) | pièce jointe | archivo adjunto | anexo |
| directory attachment, attached directory (a host directory mounted into a session) / to attach a directory | répertoire attaché / attacher | directorio adjunto / adjuntar | diretório anexado / anexar |
| clipboard | presse-papiers | portapapeles | área de transferência |
| plan mode | mode plan | modo plan | modo de planejamento |
| background task | tâche en arrière-plan | tarea en segundo plano | tarefa em segundo plano |
| blocker | blocage | bloqueo | bloqueio |
| launch (noun) | lancement | inicio | inicialização |
| fallback | repli | alternativa | alternativa |
| finding (review) | constat | hallazgo | achado |
| override (review, noun) | dérogation | anulación | exceção |
| review base | base de relecture | base de revisión | base da revisão |
| round (review round) | cycle | ronda | rodada |
| review check-in (pause for a decision) | point d'étape | consulta | consulta |
| brief writer / relation brief | rédacteur de note / note de relations | redactor de resúmenes / resumen de relaciones | redator de resumos / resumo de relações |
| push gate / pre-push hook | verrou de push / hook pre-push | bloqueo de push / hook pre-push | bloqueio de push / hook pre-push |
| stacked branch / merge base | branche empilée / base de fusion | rama apilada / base de fusión | branch empilhada / base de merge |
| staged / unstaged / untracked (Git) | indexé / non indexé / non suivi | preparado / sin preparar / sin seguimiento | preparado / não preparado / não rastreado |
| detached HEAD | HEAD détachée | HEAD separado | HEAD desanexado |
| commit (verb) | commiter | hacer commit | fazer commit |
| bind mount | montage lié | montaje bind | montagem bind |
| copy-on-write | copie sur écriture | copia en escritura | cópia na gravação |
| overcommit | surallocation | sobreasignación | sobrealocação |
| rootless (Podman) | sans root | sin root | sem root |
| loopback address | adresse de bouclage | dirección de loopback | endereço de loopback |
| container engine | moteur de conteneurs | motor de contenedores | mecanismo de contêineres |
| registry / tag / digest (image) | registre / tag / digest | registro / etiqueta / digest | registro / tag / digest |
| release (a published version) | version | versión | versão |
| build (noun) | build (m.) | compilación | build |
| installer | programme d'installation | instalador | instalador |
| scheduler | planificateur | planificador | agendador |
| placement (where the daemon runs) | emplacement | ubicación | posicionamento |
| journal / frontier (relay) | journal / frontière | diario / frontera | diário / fronteira |
| utility model | modèle utilitaire | modelo auxiliar | modelo utilitário |
| oracle | oracle | oráculo | oráculo |
| elicitation | élicitation | elicitación | elicitação |
| fleet (EC2) | flotte | flota | frota |
| ACP bridge | pont ACP | puente ACP | ponte ACP |
| teardown | démontage | desmontaje | desmontagem |
| preview (prerelease build) | préversion | versión preliminar | prévia |
| security group / launch template / to terminate / IAM role (AWS, as AWS translates them) | groupe de sécurité / modèle de lancement / résilier / rôle IAM | grupo de seguridad / plantilla de lanzamiento / terminar / rol de IAM | grupo de segurança / modelo de execução / encerrar / função do IAM |
| Tank / pace / share (usage) | Solde / rythme / part | Saldo / ritmo / proporción | Saldo / ritmo / participação |
| allowance / reset / runway (quota) | allocation / réinitialisation / autonomie | asignación / reinicio / autonomía | franquia / redefinição / autonomia |
| bell (notification) | sonnerie | aviso sonoro | sinal sonoro |
| Operator Away / I'm back | Opérateur absent / Je suis de retour | Operador ausente / He vuelto | Operador ausente / Voltei |
| Sign in | Se connecter | Iniciar sesión | Entrar |
| Next (wizard button) | Suivant | Siguiente | Avançar |
| Advanced / Interface (Settings) | Avancé / Interface | Avanzado / Interfaz | Avançado / Interface |
| Autoconfigure | Configurer automatiquement | Configurar automáticamente | Configurar automaticamente |
| Import / Voice | Importer / Voix | Importar / Voz | Importar / Voz |
| Discard / Unpin | Abandonner / Désépingler | Descartar / Dejar de fijar | Descartar / Desafixar |
| Send / Sent / Sending… | Envoyer / Envoyé / Envoi… | Enviar / Enviado / Enviando… | Enviar / Enviado / Enviando… |
| Test / Recover (buttons) | Tester / Récupérer | Probar / Recuperar | Testar / Recuperar |
| Thinking / Tool (transcript roles) | Réflexion / Outil | Razonamiento / Herramienta | Raciocínio / Ferramenta |
| Stop (button) | Arrêter | Detener | Parar |
| unanswered / required | sans réponse / obligatoire | sin responder / obligatorio | sem resposta / obrigatório |
| unpriced | sans tarif | sin precio | sem preço |
| %dm / %dh / %dd ago | il y a %d min / h / j | hace %d min / h / d | há %d min / h / d |

## Command line and daemon terms

Chosen on 2026-12-11 by the workers who converted the command line, the doctor and the daemon's answers, where the tables above were silent.

| English | Français | Español | Português (Brasil) |
|---|---|---|---|
| child (a session or agent that has a parent) | enfant | hija (*sesión hija*) | filha (*sessão filha*) |
| fence / unfence (`mj daemon fence`) | barrière | barrera | barreira |
| store (Mjolnir's database) | stockage | almacén | armazenamento |
| working tree (Git's, where the text names Git's own object) | arbre de travail | árbol de trabajo | árvore de trabalho |
| Missing (a target or profile that is no longer configured) | Manquant(e) | Inexistente (never *Ausente*, which is Away) | Inexistente (never *Ausente*, which is Away) |
| to refresh a credential or token | renouveler | renovar (*token de renovación*; never *refrescar*) | renovar |
| build (in a message that also says compilation) | build | build | build |

A session operation in progress (`Suspending`, `Resuming`, `Moving`, `Closing`, `Destroying`) is named by its noun in all three languages (*Suspension*, *Suspensión*, *Suspensão*; *Fermeture*, *Cierre*, *Fechamento*). Session states (`Working`) stay gerunds or participles as the tables above give them.

An operation's capitalised name inside a sentence (`Retry Move`, `Use Destroy`) is the command's label, capitalised: *Déplacer*, *Mover*, *Mover*. The noun of the row "move" (*déplacement*, *traslado*, *movimentação*) is for prose about the operation.
| route (a request's path through the daemon) | trajet | ruta | rota |
| record (an EC2 host's record) | enregistrement | registro | registro |
| remediation (the fix a doctor check offers) | correctif | solución | correção |
| notice (a cleanup notice, `mj notices`) | avis | aviso | aviso |
| provider (quota or model provider) | fournisseur | proveedor | provedor |
| priced / unpriced | tarifé / sans tarif | con precio / sin precio | com preço / sem preço |
| dry run | simulation | simulación | simulação |
| probe (noun) / to probe | sondage / sonder | sondeo / sondear | sondagem / sondar |
| payload | données | contenido | conteúdo |
| daemon handoff (a new daemon taking over) | transfert | traspaso | transferência |
| log | journal | registro | log |
| Nitro sandbox | bac à sable Nitro | sandbox de Nitro | sandbox Nitro |
| launch (an EC2 instance's launch) | lancement | lanzamiento | execução |
| viewer code (the web viewer's sign-in code) | code de la visionneuse | código del visor | código do visualizador |
| mirror (a published checkpoint mirror) | miroir | espejo | espelho |
| live checkpoint | point de contrôle à chaud | punto de control en vivo | ponto de controle ao vivo |
| in place (a session moved or switched where it is) | sur place | in situ | no local |
| committed / built (of a build: its commit time, its compile time) | commit du / compilé le | commit del / compilado el | commit em / compilado em |

A message that wraps an error ends with `: %w` in every language, with no space before the colon even in French: `core.ErrorChain` cuts the error chain at `": " + cause`, and the catalog test checks it.

Kept in English in every language: relay (French *relais*), snapshot, endpoint, bearer token, cookie, keepalive, diffstat, stash, skills, issue, pull request, published colour-scheme names (Darcula, Catppuccin, Solarized, Campbell, One Half; a theme named by ordinary words, such as Midnight, Light or High Contrast, is translated), and labels of other products' interfaces that their own translation does not cover (GitHub's permission names). Labels of Apple's and Windows' own interfaces take the operating system's official translation.

Feature names that are ordinary words are translated wherever they appear, labels included: the guardian (*gardien*, *guardián*, *guardião*) and the oracle (*oracle*, *oráculo*, *oráculo*). "Branch" and "build" are feminine and masculine respectively in Brazilian Portuguese (*a branch*, *o build*).

## Everyday interface words

Buttons, footer words and states recur in every file. Use these, so two workers never translate the same English two ways (a catalog holds one translation per English message, and the catalog merge reports a clash).

| English | Français | Español | Português (Brasil) |
|---|---|---|---|
| Cancel | Annuler | Cancelar | Cancelar |
| Close | Fermer | Cerrar | Fechar |
| Back | Retour | Atrás | Voltar |
| Save | Enregistrer | Guardar | Salvar |
| Save and Close | Enregistrer et fermer | Guardar y cerrar | Salvar e fechar |
| Saving… | Enregistrement… | Guardando… | Salvando… |
| Apply | Appliquer | Aplicar | Aplicar |
| OK | OK | Aceptar | OK |
| Yes / No | Oui / Non | Sí / No | Sim / Não |
| Continue | Continuer | Continuar | Continuar |
| Retry | Réessayer | Reintentar | Tentar novamente |
| Done (finished action) | Terminé | Listo | Concluído |
| Edit | Modifier | Editar | Editar |
| Add | Ajouter | Agregar | Adicionar |
| Remove | Retirer | Quitar | Remover |
| Delete | Supprimer | Eliminar | Excluir |
| Rename | Renommer | Renombrar | Renomear |
| Search | Rechercher | Buscar | Pesquisar |
| Filter | Filtrer | Filtrar | Filtrar |
| Refresh | Actualiser | Refrescar | Atualizar |
| Copy | Copier | Copiar | Copiar |
| Copied | Copié | Copiado | Copiado |
| Open | Ouvrir | Abrir | Abrir |
| Select | Sélectionner | Seleccionar | Selecionar |
| Choose | Choisir | Elegir | Escolher |
| Confirm | Confirmer | Confirmar | Confirmar |
| Enabled / Disabled | Activé / Désactivé | Activado / Desactivado | Ativado / Desativado |
| On / Off | Activé / Désactivé | Activado / Desactivado | Ligado / Desligado |
| Loading… | Chargement… | Cargando… | Carregando… |
| Unknown | Inconnu | Desconocido | Desconhecido |
| unavailable | indisponible | no disponible | indisponível |
| Default | Par défaut | Predeterminado | Padrão |
| Help | Aide | Ayuda | Ajuda |
| Details | Détails | Detalles | Detalhes |
| Error | Erreur | Error | Erro |
| Warning | Avertissement | Advertencia | Aviso |
| failed | a échoué | falló | falhou |
| Idle | Inactive | Inactiva | Ociosa |
| Working | Au travail | Trabajando | Trabalhando |
| Running | En cours d'exécution | En ejecución | Em execução |
| Stopped | Arrêtée | Detenida | Parada |
| Suspended | Suspendue | Suspendida | Suspensa |
| Blocked | Bloquée | Bloqueada | Bloqueada |
| Starting… | Démarrage… | Iniciando… | Iniciando… |
| just now | à l'instant | justo ahora | agora mesmo |
| %d minutes ago | il y a %d minutes | hace %d minutos | há %d minutos |
| model | modèle | modelo | modelo |
| effort (reasoning effort) | effort | esfuerzo | esforço |
| review / reviewer | relecture / relecteur | revisión / revisor | revisão / revisor |
| question | question | pregunta | pergunta |
| permission request | demande d'autorisation | solicitud de permiso | solicitação de permissão |
| approve / deny | approuver / refuser | aprobar / denegar | aprovar / negar |
| draft | brouillon | borrador | rascunho |
| message | message | mensaje | mensagem |
| tool call | appel d'outil | llamada a herramienta | chamada de ferramenta |
| goal | objectif | objetivo | objetivo |
| login / sign in | connexion / se connecter | inicio de sesión / iniciar sesión | login / entrar |
| Sign out | Se déconnecter | Cerrar sesión | Sair |
| upgrade (a new version of Mjolnir or a container) / update (a change, a notice) | mise à niveau / mettre à niveau; mise à jour | actualización / actualizar (*actualizar* never means refresh in Spanish) | upgrade / fazer upgrade; atualização |
| Offline | Hors ligne | Sin conexión | Sem conexão |

Session states (Idle, Working, Stopped…) describe a session, which is feminine in French, Spanish and Portuguese; the forms above agree with it. When the same English names something of another gender or number, translate it under a context (`l10n.Tc("<what it describes>", "Idle")`, see below) instead of bending the shared entry.

## Contexts

A catalog holds one translation per English message. When one English word needs two translations, the code passes a context: `l10n.Tc("sub-agent policy", "None")` in Go, `tc("sub-agent policy", "None")` in the web viewer. The catalog then lists it under `"contexts"`. Name the context by what the text describes, in plain English, and reuse an existing context name where it fits.

## French

Labels and descriptions are infinitives (`Ouvrir la session`, `Renommer l'espace de travail actif.`). Address the person as `vous`. Put a space before `:`, `;`, `?` and `!`, and write quotations in `« »` with inner spaces. Use the typographic apostrophe only if the English message does; otherwise `'`.

## Spanish

Labels and descriptions are infinitives (`Abrir la sesión`). Address the person as `tú` where a sentence must address someone. Use neutral international Spanish. Questions and exclamations open with `¿` and `¡`.

## Portuguese (Brazil)

Labels and descriptions are infinitives (`Abrir a sessão`). Address the person as `você`. Use Brazilian spelling and vocabulary (`contêiner`, `arquivo`, `tela`).
