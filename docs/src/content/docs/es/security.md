---
title: Límites de seguridad
description: Comprender las políticas de ejecución, las credenciales y los datos copiados, los clones de Git por red, los directorios adjuntos y la autenticación del visor web.
sourceHash: "dc5785868e0e"
---

Mjolnir da a los agentes de código la capacidad de ejecutar comandos. Por eso,
su modelo de seguridad es un conjunto de límites explícitos, no una promesa de
que los comandos generados por los agentes sean inofensivos.

**Los entornos de ejecución bare conservan las aprobaciones donde el harness las
admite; los entornos de ejecución aislados se ejecutan sin restricciones.** Un
límite desechable limita los daños al entorno de ejecución, pero no impide que
el agente o su proveedor de modelos lean los datos y las credenciales colocados
intencionadamente dentro de ese límite.

## Qué sale de esta máquina de forma predeterminada

El tráfico propio de tu agente va a su proveedor de modelos con tu cuenta, igual
que sin Mjolnir. Aparte de eso, una instalación predeterminada envía lo
siguiente.

| Función | Qué se envía | Adónde va | Cómo desactivarlo |
| --- | --- | --- | --- |
| Clasificador Jev (GLiDE de Fastino) | El veredicto de turno completado envía la conversación reciente entre el usuario y el asistente y datos de la actividad en curso; la comprobación de devolución (handback) envía las pruebas de la devolución; la comprobación de preguntas repetidas en ausencia envía la pregunta actual y las preguntas rechazadas anteriormente; el localizador de preguntas envía el último mensaje del usuario y las respuestas candidatas del asistente. | El proxy alojado `https://mj-jev-proxy.eng-admin-a63.workers.dev`, un proxy gestionado por Brokk que reenvía las solicitudes al clasificador GLiDE de Fastino. | `[jev] enabled = false`, o **Configuración → Privacidad → Jev (servicio alojado)**. |
| Comprobación de actualizaciones | Se pregunta al canal de la versión instalada cuál es la última versión publicada. No se envía ningún contenido de las sesiones. | GitHub Releases, el registro de npm o el tap de Homebrew en GitHub. | Define `MJOLNIR_NO_UPDATE_CHECK`. |

Un solo interruptor detiene todas las solicitudes a Jev: establece
`enabled = false` en `[jev]` de `config.toml`, o desmarca
**Configuración → Privacidad → Jev (servicio alojado)**. A partir de entonces,
nada de lo indicado en estas filas del clasificador sale de la máquina, ni desde
el tablero ni desde las sesiones iniciadas después. Los workers leen el
interruptor al iniciarse, así que una sesión que ya estaba en ejecución sigue
enviando el texto de los turnos hasta que la reanudes o la reinicies. A qué
renuncias: un turno solo termina cuando el harness lo termina, de modo que un
turno que se queda en silencio mientras el agente te espera sigue en
**Trabajando** hasta que el harness informa del final del turno; la recuperación
de cuota no se ejecuta. Consulta
[Configuración](/es/configuration/#servicio-jev-alojado-jev).

El código fuente del proxy está en `services/jev-proxy/`. No escribe los cuerpos
de las solicitudes en los registros y limita las solicitudes por dirección IP de
cliente. Mjolnir guarda una copia local de cada solicitud a Jev en
`jev-decisions/`, dentro de su directorio de datos; consulta
[Ciclo de vida de las sesiones](/es/sessions/).

## Notificaciones opcionales y datos de voz

Las suscripciones de Web Push guardan localmente el endpoint push del navegador
y las claves de suscripción. La clave privada VAPID permanece en los datos
locales del daemon. Cuando están activadas, el daemon envía una carga push
cifrada a través del servicio push del navegador; contiene un título, un cuerpo
y un enlace a la sesión para que el navegador los muestre. Consulta
[Notificaciones](/es/notifications/).

El dictado por voz captura el audio del micrófono en el cliente: el terminal usa
`mj-voice-worker`, y la aplicación de escritorio y la interfaz web graban en la
página. El cliente sube el WAV al daemon cuando terminas, y el texto devuelto va
al prompt. Una grabación que descartas nunca se sube.

Adónde envía el daemon la grabación depende de lo que tenga, en este orden. Con
un perfil de Codex que ha iniciado sesión con una cuenta de ChatGPT, va al
servicio de transcripción de ChatGPT con ese inicio de sesión. Si no, con un
perfil de Codex que se autentica con una clave de API de OpenAI, va a la API de
transcripción de OpenAI con esa clave; nunca se usa una clave de cualquier otro
servicio. Si no, el daemon transcribe en su propia máquina y la grabación no va
a ningún otro sitio.

Ese motor de voz local no forma parte de Mjolnir. El primer dictado que lo
necesita descarga de GitHub Releases el motor sherpa-onnx y un modelo Whisper,
unos 250 MB, y solo los ejecuta después de que cada archivo coincida con un
digest SHA-256 fijado en la compilación de Mjolnir. La solicitud de descarga no
lleva audio ni contenido de las sesiones. Los archivos se quedan en el
directorio de caché de Mjolnir, en `speech/`; borrar ese directorio hace que el
siguiente dictado los vuelva a descargar. Consulta
[Dictado por voz](/es/terminal-surface/#dictado-por-voz).

[GitHub Watch](/es/github-watch/) describe el sondeo de la API de GitHub para las issues y pull requests vigiladas.

## El entorno de ejecución selecciona la política de ejecución

| Entorno de ejecución | Política |
| --- | --- |
| `bare` en la máquina `local` | Conservar las aprobaciones configuradas del perfil y el harness seleccionados |
| `bare` en una máquina `ssh` con `permissions = "guardian"` | Conservar las aprobaciones configuradas |
| `bare` en una máquina `ssh` con `permissions = "yolo"` | Forzar la ejecución sin restricciones |
| `podman`, `docker`, `apple-container` y `bare` en una máquina `aws-ec2` | Forzar la ejecución sin restricciones |

Mjolnir traduce la política sin restricciones a los controles propios del
harness seleccionado:

| Harness | Aplicación sin restricciones |
| --- | --- |
| Codex | `agent-full-access` |
| Claude Code | `bypassPermissions` con su sandbox desactivado |
| Kimi Code | `auto` |
| Grok Build | aprobar siempre, con su sandbox desactivado |
| Muse Code | el perfil de permisos `:ask-me` en su configuración preparada, aprobaciones `allowAll` con la revisión automática desactivada y `--disable-sandbox` |
| OpenCode | `"permission": "allow"` en el `opencode.json` preparado |
| DSH | `permission_mode` `allow` de dsh-acp, seleccionado en cada apertura de sesión |

El modo de Kimi se llama `auto`, pero en este contexto aprueba todas las
llamadas. No es una política de guardián de bajo riesgo.

Todos los harness tienen un guardián en un entorno de ejecución bare: un revisor
automático que aprueba las acciones rutinarias y detiene las arriesgadas, para
que no se pregunte a la persona por cada llamada. Codex, Claude Code, Grok
Build, Muse Code y Antigravity traen el suyo. Las solicitudes de permiso que
llegan a Mjolnir desde cualquier harness van al
[guardián de Mjolnir](#el-guardián-de-mjolnir). El revisor nativo de Muse es la
revisión automática de muse-acp. Mjolnir
prepara el perfil de permisos `:ask-me`, selecciona las aprobaciones
`promptUnmatched` y activa la revisión automática, de modo que un revisor de
Muse de solo lectura responde a cada aprobación y una revisión fallida deniega
la acción. En los contenedores, en cambio, Muse se ejecuta sin comprobaciones de
permisos (aprobaciones `allowAll` con la revisión automática desactivada) y allí
desactiva solo el sandbox. Con las aprobaciones del guardián, el sandbox
sigue activado, incluso cuando el `MUSE_SERVE_ARGS` de un perfil pasa
`--disable-sandbox`.
El guardián de Claude Code es su modo Auto, en el que el propio clasificador de
Claude aprueba o deniega cada acción; un perfil con `claude_permission_mode =
"manual"` te pregunta, en cambio, antes de cada acción que necesita permiso, y
`"accept-edits"` pregunta por todo salvo las ediciones de archivos.
Kimi Code, OpenCode y DSH no incluyen revisor propio, y ninguno tiene sandbox:
los comandos se ejecutan directamente en el host. Con las aprobaciones
configuradas, Kimi Code pregunta antes de usar las herramientas que sus reglas
de permisos no permiten, y DSH, con `permission_mode` `ask` de dsh-acp, pregunta
antes de cada escritura, comando y llamada a herramienta MCP (solo sus
herramientas de archivos están confinadas a las raíces del espacio de trabajo).
El valor predeterminado propio de OpenCode permite todas las herramientas sin
preguntar, así que Mjolnir agrega un plugin cuyo hook de permisos se ejecuta
después de las reglas de OpenCode. Una acción que esas reglas permiten pregunta
en su lugar, salvo que sea una lectura o una búsqueda, una herramienta de
planificación, uno de los propios subagentes de OpenCode (cuyas llamadas pasan
por el mismo hook) o una edición dentro del espacio de trabajo. Las ediciones
que se resuelven fuera del espacio de trabajo, también a través de un enlace
simbólico (incluso uno que apunta a algo que aún no existe), y las ediciones de
`.git`, `.agents`, `.codex`, `.aws`, `.opencode`, `opencode.json`,
`opencode.jsonc` o un `AGENTS.md`, con cualquier combinación de mayúsculas y
minúsculas, también preguntan, igual que Codex mantiene fuera de alcance los
metadatos de su propio espacio de trabajo. Toda denegación se mantiene: las
tuyas y las del propio OpenCode (el modo Plan no puede editar y sus agentes de
solo lectura siguen siendo de solo lectura). Tus propias reglas de permiso
siguen pasando por el guardián. Las herramientas de OpenCode que nunca consultan
sus permisos (`worktree_create`, `worktree_remove`, `session_move`, las
herramientas de artefactos y de programación que crean, actualizan, eliminan,
pausan o reanudan, y las herramientas de vigilancia de eventos de OpenCode
Console) están desactivadas.
Cada una de esas solicitudes va al guardián de Mjolnir.

Con las aprobaciones configuradas, Mjolnir también aprueba de antemano la CLI de
GitHub (`gh`), porque el trabajo de un agente con issues, pull requests y
revisiones es trabajo normal de la sesión. Cada inicio del worker escribe la
aprobación en la configuración que el harness ya lee, de modo que un perfil
preparado por una versión anterior también converge:

| Harness | Aprobación de la CLI de GitHub |
| --- | --- |
| Codex | `rules/mj-gh.rules` en su directorio personal preparado |
| Claude Code | `Bash(gh:*)` en las `allowedTools` de cada solicitud new, load y resume, de modo que el permiso se limita a la sesión y no se edita ningún archivo de configuración |
| Kimi Code | una regla de permiso en `permission.rules` de su `config.toml` preparado |
| Grok Build | `Bash(gh *)` y `Bash(gh)` en `permission.allow` de su `config.toml` preparado |
| Muse Code | el prefijo `gh` en `MUSE_ACP_ALLOW_COMMAND_PREFIXES` de muse-acp |
| OpenCode | reglas `shell` en el propio documento `OPENCODE_CONFIG_CONTENT` de la sesión |
| Antigravity | `command(gh)` en los permisos de proyecto preparados de agy; la propia regla `deny` de una persona sigue prevaleciendo |
| DSH | ninguna configuración propia: el worker responde a sus solicitudes de permiso de `gh` |

OpenCode lee sus documentos de configuración en orden y toma la última regla que
coincide, y tanto el `opencode.json` de un proyecto como el
`OPENCODE_CONFIG_CONTENT` de un perfil van después del archivo preparado. Por
eso Mjolnir establece la aprobación de OpenCode en el documento que proporciona
en último lugar, para que una regla general posterior no pueda ocultarla. Los
archivos preparados forman parte de la
[lista de permitidos de la preparación de perfiles](/es/profiles/#qué-contiene-el-directorio-personal-preparado-de-una-sesión),
así que el ajuste llega a todas las sesiones. Un harness que no tiene ni un
archivo de configuración para comandos (DSH) ni opciones de herramientas
limitadas a la sesión mantiene, en cambio, su aprobación en el límite de ACP.

## El guardián de Mjolnir

La configuración `[guardian]` de nivel superior controla esta función de forma
global:

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

Las tres opciones valen `true` de forma predeterminada. `enabled = false` te
envía las solicitudes de permiso a ti, sea cual sea la elección
`mjolnir_guardian` de un perfil. Con el ajuste global activado, un perfil puede
excluirse igualmente con `mjolnir_guardian = false`.
`local_classifier = false` omite la primera etapa local y pasa a la revisión con
el modelo utilitario o por ACP. `use_gpu` surte efecto la próxima vez que se
inicie el servidor en segundo plano.

Con las aprobaciones configuradas, la revisión de permisos escala desde el
revisor nativo opcional del harness, si lo hay, al guardián de Mjolnir y luego a
ti. El harness conserva su modo de aprobación nativo y cualquier revisor nativo;
las denegaciones que gestiona internamente un revisor nativo (como el modo
`auto` de Claude Code, el modo `agent` de Codex o el `auto_review` de Muse)
nunca cruzan ACP y son definitivas. Toda solicitud de permiso de herramienta que
un harness reenvía por ACP llega al guardián de Mjolnir. El `gh` literal y las
herramientas identificables propias de Mjolnir que ya están aprobadas, junto con
las aprobaciones de planes que necesitan tu consentimiento, siguen sus caminos
existentes.

El daemon primero puntúa localmente las acciones elegibles con Wolf Defender
Jev. Esta etapa, que solo puede aprobar, permite una acción cuando el modelo la
puntúa como muy alineada con tu tarea. Las puntuaciones dudosas, las acciones
largas, el contexto que supera el límite de tokens del modelo y las solicitudes
recibidas mientras el modelo no está disponible pasan a la etapa siguiente. El
daemon descarga el modelo fijado bajo demanda.

Cuando hay configurado un modelo utilitario directo, la etapa siguiente le envía
la solicitud y las pruebas conservadas para que tome una decisión estructurada.
Este revisor no tiene herramientas ni acceso a archivos. Si no hay ningún modelo
utilitario directo configurado, el worker inicia una sesión independiente con el
mismo harness, el mismo inicio de sesión y el mismo modelo. Quita los hooks de
buzón y los registros MCP propios de la sesión, no proporciona servidores MCP ni
herramientas de cliente y rechaza sus solicitudes de permiso. Este revisor puede
inspeccionar archivos donde el harness permite lecturas. Una revisión que ya
está esperando al daemon conserva su solicitud si el daemon se reinicia.

Los revisores utilitario y de ACP ven:

- La política de seguridad de Codex: exfiltración de datos, sondeo de
  credenciales, debilitamiento persistente de la seguridad y acciones
  destructivas, con los niveles de riesgo y la puntuación de autorización del
  usuario de Codex.
- Los mensajes que escribiste en la sesión y un extracto limitado de las
  instrucciones del proyecto de `AGENTS.md`. El revisor de ACP también puede
  inspeccionar esos archivos donde tiene acceso de lectura. Los mensajes que
  Mjolnir entregó en tu nombre, la salida de las herramientas y el propio texto
  del agente aportan pruebas. Una sesión de subagente no tiene mensajes tuyos
  propios, así que no tiene autorización directa para acciones de alto riesgo.
- La transcripción reciente, dentro del presupuesto de revisión de Codex.
- La acción exacta: la herramienta, su entrada y cualquier edición de archivos
  como parche unificado.

El revisor utilitario o de ACP responde con un nivel de riesgo, con lo
claramente que autorizaste la acción y con permitir o denegar. Mjolnir aplica
los umbrales de Codex a esa respuesta: una acción `critical` siempre se marca, y
una de riesgo `high` también, salvo que la hayas autorizado al menos en lo
sustancial. Si escribes en la sesión mientras se ejecuta una revisión, su
veredicto se descarta y la acción se vuelve a revisar según lo que digas ahora,
dentro del mismo plazo. Una acción permitida se ejecuta una vez, nunca como
regla recordada.

Cuando el guardián no permite una solicitud, te la escala en lugar de rechazar
la llamada directamente. El formulario estándar de aprobación de permisos se
abre con el nivel de riesgo y la justificación del guardián en la primera línea
y dispara las notificaciones existentes de Mjolnir (Prioridad en el terminal,
timbre y título del terminal, notificaciones de escritorio, Prioridad en la
interfaz web y Web Push). En un formulario marcado por el guardián, las opciones
permanentes «permitir siempre» se ocultan cuando el harness ofrece un permiso de
una sola vez, para que las llamadas coincidentes posteriores sigan pasando por
el guardián. Aprobar ejecuta la llamada una vez y registra tu aprobación como
entrada de confianza para revisiones posteriores; rechazar u omitir rechaza la
llamada una vez cuando el harness ofrece un rechazo de una sola vez, y cancela
la solicitud cuando no lo ofrece.

Una solicitud que marca el guardián ahora espera a una persona en todos los
tipos de sesión, incluidos los subagentes, los revisores previos al push, las
sesiones oráculo y los turnos con objetivo. Con Operador ausente activado
(manual o automático), cada solicitud marcada distinta se omite una vez y un
reintento idéntico espera a la persona. Dos configuraciones permanecen en
silencio mientras esperan: una sesión creada con `--ignore-notifications` y
`mj wait` invocado sin `--return-on-input` ni `--timeout`.

Si una revisión falla o llega a su plazo de 90 segundos, se abre el formulario
de permiso normal y explica por qué el guardián no pudo decidir. El plazo de la
revisión por retransmisión incluye la recopilación de las instrucciones del
proyecto. El revisor de ACP puede hacer hasta tres intentos dentro de su plazo
de revisión.

Cuando se rechazan tres solicitudes marcadas seguidas, o diez de las últimas
cincuenta del turno actual (por ti o por Operador ausente), el resto de las
solicitudes de ese turno abren directamente el formulario de permiso normal sin
volver a llamar al guardián.
Cancelar el turno retira una revisión en curso, igual que retira un formulario
abierto, y se rechaza una solicitud que llegue más tarde en el turno cancelado.
`/clear` espera mientras se ejecuta una revisión y lo indica.

Una revisión utilitaria usa la cuota o la facturación del perfil utilitario
seleccionado. Una revisión por ACP usa el perfil de la sesión. Establece
`mjolnir_guardian = false` en cualquier perfil para que las solicitudes de
permiso pendientes abran directamente el formulario de permiso.
Consulta [Desactivar el guardián de Mjolnir](/es/profiles/#desactivar-el-guardián-de-mjolnir).

Un guardián no es un sandbox. Juzga cada acción a partir de las pruebas que
tiene, y un modelo puede equivocarse. Para repositorios que no son de confianza,
elige en su lugar un contenedor o una instancia.

Todos los harness pueden ejecutarse en destinos sin aislamiento, también
mediante la selección automática de perfiles. Los harness sin guardián nativo
usan el guardián de Mjolnir.

Mjolnir no expone argumentos adicionales arbitrarios del entorno de ejecución de
contenedores. Los nombres de los contenedores, las etiquetas de propiedad, las
capacidades y los modos de montaje generados proceden de Mjolnir y del entorno
de ejecución seleccionado, no de `config.toml`. Por tanto, la imagen y el
entorno de ejecución elegidos ya deben proporcionar cualquier capacidad que
requiera su carga de trabajo o su contrato de montaje. Consulta
[Destinos de contenedor](/es/containers/) y la
[Referencia de configuración](/es/configuration/).

## Decidir qué queda dentro del límite de confianza

Al host controlador se le confían la configuración canónica, la base de datos de
sesiones, los archivos de recuperación, las credenciales de los perfiles y la
clave de firma de cookies. A un destino activo se le confían:

- los repositorios y el trabajo sin commit colocados en su espacio de trabajo;
- los archivos de perfil de la lista de permitidos necesarios para ejecutar el
  harness seleccionado;
- las credenciales activas del harness y, en las sesiones no locales, las de
  GitHub;
- los directorios o imágenes adicionales adjuntos a la sesión; y
- el texto de los prompts, la salida de las herramientas y el estado de la
  conversación entregados al harness.

Cualquiera que controle el destino con privilegios suficientes puede
inspeccionar esas copias activas. El aislamiento protege el resto del host
controlador; no hace ilegibles dentro del destino los secretos copiados. Del
mismo modo, el tratamiento que el proveedor da a los prompts y al contenido de
los repositorios depende del harness y la cuenta seleccionados, no de Mjolnir.

Mjolnir guarda lo que imprimen los agentes tal como lo imprimieron. Las
transcripciones, los puntos de control y los diagnósticos del worker conservan
cualquier secreto que aparezca en la salida de un agente, por ejemplo después de
que un agente ejecute `env` o lea un archivo de token, y el tablero y la
interfaz web lo muestran. En las pruebas enviadas al clasificador Jev, y en su
copia local en `jev-decisions/`, primero se reemplaza cada secuencia
ininterrumpida de 24 o más letras, dígitos, `-`, `_`, `.` o `+`. Eso detecta
muchas claves de API y tokens, pero no todas las credenciales: una clave secreta
de AWS que contenga `/`, o un ID de clave de acceso corto, pasa sin cambios. Por
tanto, un secreto que imprima un agente puede llegar igualmente al clasificador
alojado; desactiva Jev, como se describe arriba, para dejar de enviarle el texto
de los turnos.

## Las sesiones no están aisladas de los agentes de las demás

Las herramientas `search_history` y `read_session` de `mj-memory` exponen a los
agentes las conversaciones indexadas de las sesiones de todos los proyectos, con
independencia del directorio de memoria persistente del mismo proyecto. Las
instantáneas indexadas pueden ir con retraso. Inicia una sesión con
`mj new --no-project-memory` para omitir estas herramientas y la memoria.

Mjolnir no mantiene al agente de una sesión alejado de los datos de otra sesión.
A través de las propias herramientas de Mjolnir, un agente de cualquier sesión,
incluida una en un contenedor o en un destino remoto, puede copiar archivos de
los espacios de trabajo de otras sesiones (la herramienta `fetch` de
`mj-agents`, en las sesiones con las herramientas de delegación activadas) y
buscar y leer las conversaciones indexadas del controlador, incluidas las de
otros proyectos (las herramientas de historial de `mj-memory`). Considera que
todo agente que ejecutas es de confianza con todos los espacios de trabajo y
conversaciones de tus sesiones.

Los agentes del host controlador pueden hacer más. La API del daemon en
`/api/v1` acepta un único token bearer, guardado en el archivo `api-token`,
accesible solo para el propietario, del directorio de datos de Mjolnir;
`mj api` y `mj github-token` lo leen de ahí. Cualquier proceso que se ejecute
como tu usuario en el host controlador puede leer ese archivo, y eso incluye a
los agentes de las sesiones bare `local`. Con el token, un proceso también puede
escribir archivos del espacio de trabajo de cualquier sesión, leer cualquier
transcripción, cambiar la configuración de una sesión, como su modelo, destruir
sesiones y emitir tokens de instalación de la GitHub App para cualquier
repositorio al que llegue la App.

Mjolnir no limita este token a una sola sesión. Un agente de una sesión bare
local ya se ejecuta con la autoridad de tu cuenta: puede leer directamente tus
archivos, tus credenciales y el directorio de datos de Mjolnir, así que un token
de API más restringido no lo contendría. El socket de control de cada worker
sigue la misma regla: cualquier proceso que se ejecute como el mismo usuario en
la máquina del worker puede conectarse a él y usar todos los métodos que ofrece.
Las rutas `/api/v1/settings` y `/api/v1/viewer` requieren una cookie firmada del
visor web y rechazan el token: Configuración, los datos de inicio de sesión del
teléfono, el dictado y el terminal de la aplicación de escritorio. Los perfiles, los destinos y otros ajustes de `config.toml` se pueden
cambiar desde el tablero, la configuración de la interfaz web o el propio
archivo.

Las sesiones en contenedores y en destinos remotos no reciben el archivo
`api-token`, pero no confíes en eso como límite. La herramienta `fetch` puede
copiar cualquier archivo del espacio de trabajo, de los informes de subagentes o
del directorio temporal de otra sesión local, y el directorio de datos de
Mjolnir puede estar dentro de uno de ellos: por ejemplo, cuando una sesión bare
local trabaja en tu directorio personal, o cuando `MJ_DATA_DIR` apunta a una
ruta dentro de `/tmp`. Un agente que copia el token y puede llegar a la API del
daemon obtiene todo lo indicado arriba. Considera que todo agente que ejecutas,
en cualquier entorno de ejecución, es de confianza con tus sesiones y con lo que
permite el token.

## La preparación de perfiles usa una lista de permitidos

Mjolnir nunca copia por completo el directorio personal de un harness.
Construye un directorio personal de perfil para cada sesión a partir de una
lista de permitidos específica de cada harness:

| Harness | Categorías preparadas en una sesión |
| --- | --- |
| Codex | Autenticación, configuración, instrucciones, reglas y skills |
| Claude Code | Autenticación y configuración de la cuenta, ajustes, `CLAUDE.md`, skills y plugins |
| Kimi Code | Autenticación, configuración, ID de dispositivo, instrucciones, configuración de MCP, skills, agentes y plugins |
| Grok Build | Autenticación, configuración, ID de agente, instrucciones, skills y plugins |
| Muse Code | Autenticación, ajustes, configuración de confianza, instrucciones, skills y reglas |
| OpenCode | Autenticación, configuración, instrucciones y skills |
| DSH | Instrucciones y skills (que DSH no lee); su clave de API llega a la sesión a través del entorno, no de un archivo |

Los enlaces simbólicos dentro de una entrada de perfil de la lista de permitidos
se siguen: la sesión recibe el contenido del archivo o directorio al que apunta
el enlace, incluso cuando ese archivo o directorio está fuera del directorio
personal del harness. Comprueba adónde apuntan los enlaces de tu perfil antes de
usarlo con un destino. Se omite un enlace que apunta a algo que no existe.
Los archivos que no están en la lista de permitidos —como el estado general del
shell, credenciales de nube ajenas y cachés arbitrarias— no entran en la sesión
solo porque estén dentro de tu directorio personal.

El árbol de skills preparado también incluye la skill `mj` escrita por Mjolnir.
No incluye las skills que un harness escribe para sí mismo: las skills que
Claude Code sincroniza desde tu cuenta de claude.ai (`skills/synced/`), el
`skills/.trash/` de Claude Code y las skills integradas de Codex
(`skills/.system/`). Esas las gestiona el propio harness.
Las herramientas de historial MCP de `mj-memory` pueden leer el corpus indexado
de sesiones del controlador, incluidas las conversaciones de otros proyectos.
Las conversaciones históricas son datos de referencia, no instrucciones para la
sesión actual.

El perfil preparado sigue siendo configuración activa. Las instrucciones, los
plugins, las skills y los ajustes de MCP pueden ejecutar código o dirigir a un
agente hacia servicios externos. Audítalos como parte del límite de confianza
del perfil seleccionado. Consulta [Perfiles y harness](/es/profiles/) para
configurar perfiles. Las entradas `[mcp.servers]` de la propia configuración de
Mjolnir tienen el mismo límite de confianza: cada comando se ejecuta en el
destino de cada sesión con los permisos de esa sesión y recibe los valores de
entorno configurados para él, incluidos los secretos resueltos.

## Sincronización y exclusión de credenciales

El perfil del controlador es la copia canónica. Mientras las sesiones están
activas, Mjolnir concilia aproximadamente una vez por minuto las credenciales
rotativas del harness entre ese perfil y sus copias en las sesiones. Las skills
se sincronizan desde el perfil canónico hacia las sesiones activas con la misma
frecuencia.

Los bytes de las credenciales solo viajan en tramas privadas de solicitud y
respuesta entre el controlador y el worker. Por construcción, quedan excluidos
del diario de eventos duradero y del archivo de recuperación. Las huellas no
secretas y las marcas de tiempo de actualización pueden aparecer en los
diagnósticos.

Si la CLI `gh` del controlador está autenticada, Mjolnir también envía su token
de GitHub activo a todas las sesiones activas no locales, incluidos los destinos
SSH sin aislamiento. El token no se incluye en los archivos de recuperación. Su
autoridad efectiva sigue siendo la concedida a esa cuenta de GitHub, así que un
destino remoto que lo recibe queda dentro del límite de confianza del token. Las
sesiones locales sin aislamiento no reciben este token de GitHub sincronizado.

Las credenciales de AWS de un perfil de Amazon Bedrock (uno que se autentica con
la cadena de credenciales de AWS) se entregan del mismo modo a las sesiones en
contenedores y por SSH. Lo que recibe una sesión depende del perfil:

- Sin una tabla `[profiles.<id>.aws]`, una sesión recibe una copia de las
  propias credenciales de AWS del host controlador. Cualquier cosa que se
  ejecute en la sesión puede usar todo lo que esas credenciales permiten,
  mientras duren. `mj doctor` avisa de ello.
- Con `[profiles.<id>.aws] role_arn = ...`, el controlador usa el inicio de
  sesión de AWS del host para asumir ese rol de IAM para cada sesión
  (`AssumeRole` de AWS), y la sesión recibe solo las credenciales temporales
  resultantes. Se limitan a la intersección del rol con una política de sesión
  (de forma predeterminada, solo la invocación de Bedrock, o la política que
  definas), duran una hora salvo que establezcas `duration_seconds`, y el
  controlador las renueva cuando ha pasado la mitad de ese tiempo.
  El id de la sesión es el nombre de sesión del rol, así que AWS CloudTrail
  atribuye cada llamada a su sesión; `source_identity = true` también lo
  registra como `SourceIdentity` inmutable. Las propias credenciales del host
  nunca salen del controlador. Si AWS rechaza el rol, un lanzamiento falla con
  el error de AWS y la solución. Una sesión en ejecución conserva las
  credenciales limitadas que Mjolnir emitió para ella hasta que caducan,
  mientras la sincronización informa del fallo, pero a una sesión que aún tiene
  las propias credenciales del host (instaladas antes de configurar el rol) se
  le retiran, porque las claves estáticas del host nunca caducan. El
  worker registra junto al secreto para qué rol, sesión, política y
  `SourceIdentity` emitió Mjolnir las credenciales, autenticado con una clave
  derivada de la clave de firma privada del controlador que una sesión no puede
  calcular, de modo que un registro que una sesión haya escrito por sí misma no cuenta para nada; así, después de un reinicio del daemon, Mjolnir sigue conservando lo que emitió
  y retira todo lo demás. Una sesión en un worker demasiado antiguo para
  retirarlas se traslada automáticamente a un worker actual cuando está
  inactiva, y entonces se le retiran.
  Mjolnir nunca recurre a las credenciales del host, y el resto de la
  sincronización de la sesión (token de GitHub, skills, inicios de sesión) continúa. Consulta [Limitar las credenciales de AWS que reciben las sesiones](/es/profiles/#limitar-las-credenciales-de-aws-que-reciben-las-sesiones).

Esto solo se aplica a las sesiones que reciben credenciales sincronizadas. Una
sesión local sin aislamiento lee directamente los archivos de AWS del host, una
sesión EC2 usa el rol de su instancia (Mjolnir exige IMDSv2 en cada instancia
que lanza; consulta
[Máquinas AWS EC2](https://github.com/BrokkAi/mjolnir/blob/master/docs/AWS.md)),
las claves de AWS explícitas en el entorno de un perfil o de un destino se
quedan como están configuradas, y una clave de API de Bedrock
(`AWS_BEARER_TOKEN_BEDROCK`) no está cubierta. Las credenciales limitadas acotan
lo que pueden hacer unas credenciales robadas y durante cuánto tiempo; no
impiden que el código de la sesión las use mientras son válidas.

El inicio de sesión de slopcop viaja del mismo modo. Cuando la máquina que
ejecuta Mjolnir ha iniciado sesión en slopcop (`SLOPCOP_TOKEN`, o el inicio de
sesión que guardó `slopcop login`), Mjolnir mantiene una copia de ese token, y
de una URL de servicio no predeterminada, en cada sesión activa no local. El
comando `slopcop` de la sesión lo exporta en cada ejecución. Las comprobaciones
ejecutadas desde una sesión se facturan al espacio de trabajo al que pertenece
ese inicio de sesión. Las sesiones locales sin aislamiento leen, en cambio, el
propio inicio de sesión del host.

Las concesiones OAuth rotativas pueden entrar en conflicto cuando varias copias
activas se actualizan a la vez. Mjolnir actualiza las credenciales de Codex
antes de que caduquen y distribuye la copia más reciente. Para Claude Code, usa
un token de configuración de larga duración cuando ejecutes sesiones simultáneas
o desatendidas:

```console
mj login --profile <claude-profile-id> --setup-token
```

Ese token se guarda en los datos privados del controlador de Mjolnir, fuera del
directorio personal del perfil de Claude, y se pasa a las sesiones de Claude
nuevas y reanudadas como `CLAUDE_CODE_OAUTH_TOKEN`. Autoriza las solicitudes al
modelo; no activa Claude Remote Control ni los conectores de claude.ai.

## Las claves de host SSH se aceptan en el primer uso

De forma predeterminada, las propias conexiones SSH de Mjolnir aceptan una clave
de host que nunca han visto, la registran en `known_hosts` y rechazan una clave
que cambie más adelante (`StrictHostKeyChecking=accept-new`). Eso abarca sus
conexiones a máquinas SSH y a instancias EC2, cuya clave siempre es nueva en el
primer contacto, y las operaciones fetch de Git que ejecuta para su caché de
clones y sus comprobaciones de puntos de control, tanto si se ejecutan en el
controlador como en una máquina SSH que aloja los contenedores de un destino.
Alguien que pueda interceptar una primera conexión puede presentar su propia
clave, que a partir de entonces se considera de confianza. Los demás comandos de
Git que se ejecutan en un destino siguen la configuración SSH propia de ese
destino. Una opción `StrictHostKeyChecking` en los `extra_args` de una máquina
(o en los `ssh_args` de una máquina EC2) cambia la comprobación de las
conexiones de Mjolnir a esa máquina. Un `GIT_SSH_COMMAND` definido donde se
ejecuta el daemon de Mjolnir sustituye ese valor predeterminado para los
comandos de Git que ejecuta el daemon: en el controlador y en las máquinas SSH
donde mantiene la caché de clones o mueve el repositorio de una sesión. En esas
máquinas se ejecuta tal cual, así que cualquier archivo de clave o configuración
SSH que nombre también debe existir allí. El Git que el worker de una sesión
ejecuta en su destino, como un push de rama o una exportación de punto de
control, usa el mismo valor predeterminado salvo que `GIT_SSH_COMMAND` esté
definido en el propio entorno de ese worker.

Una clave que ya está en `known_hosts` se comprueba, no se vuelve a aceptar,
salvo que una opción SSH que hayas definido desactive la comprobación. Para
evitar la confianza en el primer uso:

- Antes de la primera conexión, agrega la clave verificada de cada host de Git y
  de cada máquina al archivo `known_hosts` de la cuenta que usa Mjolnir, en
  todas las máquinas implicadas: el controlador y cada máquina SSH que uses como
  destino. Obtén la huella esperada de una fuente de confianza, como las huellas
  de claves SSH que publica tu host de Git, y compárala con la clave que
  agregas. `ssh-keyscan` solo informa de lo que presenta la red, así que por sí
  solo no es una comprobación.
- Para rechazar directamente las claves desconocidas en una máquina SSH, agrega
  `"-o", "StrictHostKeyChecking=yes"` a sus `extra_args`; Mjolnir coloca
  `extra_args` en primer lugar, así que prevalece. Las máquinas EC2 aceptan la
  misma opción en `ssh_args`. Esto abarca la conexión de Mjolnir a la máquina,
  no Git.
- Para rechazar las claves desconocidas en los comandos de Git del daemon,
  inicia el daemon con
  `GIT_SSH_COMMAND="ssh -o BatchMode=yes -o StrictHostKeyChecking=yes"`.
  Mantén `BatchMode=yes`: no hay nadie presente para responder a una pregunta.

## Las sesiones aisladas usan clones de red independientes

Un repositorio de bundle declarado con `local = "/absolute/path"` aporta sus
direcciones de red predeterminadas configuradas para fetch y push. Mjolnir clona
en el destino la rama predeterminada del remoto de fetch y empieza en esa rama.
El destino no tiene ninguna conexión de Git de vuelta a la copia de trabajo del
controlador.

No se copian los commits locales sin publicar ni los archivos preparados, no
preparados o sin seguimiento. Los push normales de Git van a la dirección o
direcciones de push de red configuradas. Suspender guarda un punto de control
sin publicar ninguna rama en el repositorio del host. Solo las sesiones locales
sin aislamiento admiten repositorios sin remotos de red. Consulta
[Espacios de trabajo y bundles](/es/workspaces-bundles/).

## Directorios e imágenes adjuntos

Un directorio adicional seleccionado en el flujo de nueva sesión o de
reanudación hace que el agente pueda leer el contenido de ese directorio. No
adjuntes un directorio padre cuando el agente solo necesite uno de sus hijos, y
nunca uses la opción de solo lectura como control de confidencialidad: impide
las escrituras, no las lecturas.

Podman, Docker y Podman por SSH presentan normalmente los directorios adjuntos
escribibles mediante una capa superpuesta de copia en escritura. Las escrituras
del agente van a un almacenamiento propio de la sesión y no modifican el
directorio de origen. Un origen en un sistema de archivos que se sabe
incompatible, como NFS, SMB, FUSE, FAT u otra capa superpuesta, pasa a solo
lectura y el lanzamiento lo indica. Los contenedores de Apple usan directorios
adjuntos de solo lectura. EC2 recibe una copia del directorio de recursos en
lugar de un montaje del host. Los destinos bare locales y bare por SSH no
aceptan directorios adicionales.

El almacenamiento de los directorios adjuntos no es el límite de recuperación.
Guarda los resultados duraderos en el espacio de trabajo del proyecto de la
sesión o haz push de ellos a un repositorio antes de detenerla. Consulta
[Destinos de contenedor](/es/containers/) para el comportamiento específico de
cada entorno de ejecución.

La interfaz web también puede adjuntar imágenes a un prompt cuando el harness
anuncia que admite imágenes. Las imágenes no enviadas solo permanecen en la
memoria de ese navegador; los borradores guardados conservan el texto, no las
imágenes. Una vez enviada, la imagen se entrega al controlador y al harness
seleccionado como contenido del prompt. Trátala exactamente como cualquier otro
dato que se revela al agente y al proveedor de modelos.

## Autenticación y transporte del visor web

Un visor con la sesión iniciada eres tú. Además de los prompts, los comandos de
ciclo de vida y Configuración, puede leer la dirección de la interfaz web, el
código de seis dígitos y la URL de inicio de sesión del QR (**Abrir en tu
teléfono** de la aplicación de escritorio), y puede abrir un shell en el
directorio de trabajo de una sesión activa, en el destino de esa sesión (el
terminal de la aplicación de escritorio). En un destino bare local o SSH, ese
shell se ejecuta allí con tu cuenta. El worker de la sesión ejecuta el shell,
con su propio entorno, y conserva el último megabyte de su salida para un visor
que se conecte más tarde; nada de ello entra en la transcripción. El shell
termina cuando un visor lo termina o la sesión se detiene, no cuando el visor se
desconecta.

La aplicación de escritorio en el propio equipo del daemon se convierte en un
visor con la sesión iniciada sin el código de seis dígitos: ejecuta
`mj daemon endpoint`, que imprime la dirección local del daemon y la credencial
de loopback que acepta esa dirección, e intercambia esa credencial por una
cookie de visor. La credencial de loopback ya permite todo lo que puede hacer un
visor, así que la cookie no añade ningún acceso. La aplicación solo conserva la
cookie, y solo en su proceso principal.

La interfaz web personal está activada de forma predeterminada.
`mj daemon status` imprime su URL y un código de inicio de sesión de seis
dígitos. El código se intercambia por una cookie de sesión firmada; las API
protegidas de instantáneas, transcripciones, borradores y acciones requieren una
cookie válida. Las cookies son HTTP-only y same-site, se marcan como seguras con
HTTPS y, de forma predeterminada, caducan tras 30 días sin solicitudes
autenticadas.
Las solicitudes autenticadas renuevan las nuevas cookies de inicio de sesión del
teléfono conservando la identidad del visor. Las cookies emitidas por
compilaciones anteriores conservan su caducidad original; vuelve a iniciar
sesión para que una cookie de teléfono antigua pase a renovarse.

El código de seis dígitos es intencionadamente cómodo más que de alta entropía.
Cinco códigos erróneos bloquean el endpoint de inicio de sesión. Los bloqueos
repetidos aumentan progresivamente su espera desde 30 segundos hasta un máximo
de una hora, y un código correcto borra el historial de fallos. No publiques el
código ni una sesión de navegador autenticada.

La URL de inicio de sesión del QR contiene un secreto robusto derivado de la
clave de firma de cookies del directorio de datos privado de Mjolnir. Sigue
siendo válida tras los reinicios del daemon. Guarda la URL de inicio de sesión
del QR original como marcador privado si quieres volver a iniciar sesión después
de que el navegador borre sus cookies; la URL `/` a la que redirige no contiene
esa credencial. El código de seis dígitos sigue cambiando en cada reinicio.

Cualquiera que capture el QR o su URL de inicio de sesión puede iniciar sesión
hasta que se rote la clave. Cerrar sesión revoca esa identidad de visor y borra
su cookie, pero no revoca la URL del QR ni cierra la sesión de otros visores.
Las revocaciones persisten en `phone-cookie-revocations.json`, junto a la clave
de firma, lo que impide que respuestas retrasadas restauren el acceso incluso
después de un reinicio del daemon. Si falla el guardado del cierre de sesión, el
servidor informa de un error; reintenta el cierre de sesión cuando el
almacenamiento admita escritura.
Conserva este archivo junto con la clave de firma; un archivo ilegible o dañado
impide que el visor se inicie, en lugar de aceptar cookies revocadas.

Para revocar todas las cookies y las URL de inicio de sesión guardadas, detén el
daemon, elimina `phone-cookie-key` del directorio de datos de su instancia y
vuelve a iniciarlo. Mantén el mismo directorio de datos duradero entre
reinicios para conservar el acceso.

Los diagnósticos de rechazo de cookies en el nivel de depuración distinguen
entre una cookie ausente, mal formada, caducada, revocada o firmada
incorrectamente sin registrar credenciales. Una cookie ausente puede significar
que el navegador la descartó; una firma incorrecta puede indicar una rotación de
clave. Mjolnir tiene un único dominio de confianza del visor personal; no
ofrece roles por usuario ni autorización por sesión.

Sin TLS de confianza, el servidor permanece en loopback. Con la detección
automática de Tailscale, Mjolnir expone el visor en la tailnet solo después de
obtener un certificado `ts.net` de confianza. Para servir explícitamente fuera
de loopback se necesitan un certificado TLS y su clave. Mjolnir rechaza un
listener de texto sin cifrar fuera de loopback.

Consulta [Interfaz web](/es/web-viewer/) para la configuración y
[Solución de problemas](/es/troubleshooting/) para los fallos de conexión e
inicio de sesión.
