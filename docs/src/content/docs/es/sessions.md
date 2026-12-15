---
title: Ciclo de vida de las sesiones
description: Crear, poner en cola, desconectar, guardar puntos de control, detener, reanudar, importar y recuperar sesiones de Mjolnir.
sourceHash: "2140ff9eafd1"
---

Una sesión de Mjolnir es una conversación duradera más el destino en el que se ejecuta su harness de código. El tablero puede ir y venir: el worker del lado del destino es dueño de la cola de prompts duradera y del diario de eventos, mientras que el daemon de cada usuario se encarga de la conexión, del ciclo de vida y de la orquestación de los puntos de control, además de mantener una proyección local de ese estado.

## Símbolos de estado de las sesiones

Cada fila de sesión del terminal empieza con un símbolo de estado fijo. Los símbolos siguen visibles en los proyectos plegados, las listas de sesiones minimizadas, las barras laterales estrechas y las vistas previas de los espacios de trabajo.

| Símbolo | Estado |
| --- | --- |
| `◐` | Trabajando, incluidas las revisiones y los comandos en segundo plano |
| `!` | Esperando tu respuesta o una decisión de revisión |
| `✓` | Inactiva con actividad no leída, o una revisión limpia completada |
| `○` | Inactiva sin actividad no leída, incluido un subagente en reposo (su fila indica «En reposo») |
| `·` | Actividad aún no disponible |
| `?` | Desconectada o inaccesible |
| `×` | Fallida o perdida |
| `↑` | Iniciando |
| `↻` | Reanudando |
| `⇄` | Trasladándose |
| `▣` | Guardando un punto de control |
| `↓` | Suspendiéndose, o un subagente que se detiene porque su sesión principal se está suspendiendo |
| `■` | Suspendida |
| `⊗` | Destruyéndose |

Un fallo tiene prioridad sobre un worker inaccesible, que tiene prioridad sobre una solicitud de respuesta, que a su vez tiene prioridad sobre la actividad no leída. Leer una sesión completada cambia su marca de verificación por el círculo de inactividad.

Con el conjunto de símbolos ASCII (**Configuración → Avanzado → Símbolos**, o automáticamente en
un terminal sin UTF-8), los mismos estados se leen `*` trabajando, `!` esperando, `+`
no leída, `-` inactiva, `.` desconocido, `?` inaccesible, `x` fallida, `^` iniciando, `~`
reanudando, `<>` trasladándose, `#` guardando un punto de control, `v` suspendiéndose, `=` suspendida y `X`
destruyéndose.

Para los controles y la entrega de las notificaciones, consulta [Notificaciones](/es/notifications/).

## Necesita atención

Una sesión necesita atención cuando te está esperando en lugar de trabajar. Hay cuatro motivos, del más urgente al menos urgente:

1. `×` **Fallida**: la sesión, su última detención o su último traslado, o su revisión fallaron.
2. `?` **Inaccesible**: no se puede contactar con el worker, así que nada de lo que se muestra sobre la sesión está actualizado.
3. `!` **Requiere respuesta**: el agente hizo una pregunta, o una revisión produjo hallazgos que hay que responder.
4. `✓` **No leída**: el turno terminó y nadie ha leído lo que dijo.

Una sesión que está trabajando, iniciándose, suspendiéndose o que ya se ha leído no necesita atención.

Cada pestaña de espacio de trabajo lleva el símbolo más urgente entre sus propias sesiones y cuántas de ellas están marcadas, como en `Default !2`. Una pestaña sin nada marcado no lleva distintivo. El encabezado de un proyecto plegado y un panel Sesiones minimizado llevan el mismo distintivo.

`prefix+o` abre la siguiente sesión que te necesita, en ese orden, y cambia de espacio de trabajo cuando la siguiente está en otra pestaña. `prefix+a` marca todas las sesiones como leídas, lo que solo borra el motivo `✓`; las preguntas, los fallos y las sesiones inaccesibles siguen marcados. Consulta [Sesiones que te necesitan](/es/terminal-surface/#sesiones-que-te-necesitan).

Una sesión detenida cuyo fallo te necesita se queda en Sesiones hasta que la reanudes, descartes la notificación o la destruyas. `prefix+o` selecciona su fila. Enter la reanuda, y `.` abre sus acciones, que incluyen **Descartar la notificación** y **Destruir la sesión**.

## Crear una sesión

Pulsa **Crear**, `n`, `N` o `prefix+c` en cualquier parte del tablero del
terminal. El asistente completo resuelve cuatro cosas:

1. Un [perfil](/es/profiles/) selecciona Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH o Antigravity y las credenciales que se usarán.
2. Un [destino](/es/targets/) selecciona el entorno local, de contenedor, SSH o EC2.
3. Un origen de proyecto proporciona el directorio de trabajo: un [bundle](/es/workspaces-bundles/) para un destino gestionado, o un directorio existente para un destino bare. Un directorio bare local no tiene por qué ser una copia de trabajo de Git; un directorio bare por SSH, sí.
4. Una revisión final del inicio, con directorios adjuntos opcionales y el tamaño del contenedor de cada sesión cuando el destino lo admite.

Cuando solo hay un destino disponible y no tiene tamaño que ajustar, el asistente
elige ese destino y se salta el paso del destino. Por ejemplo, en un host sin
Podman ni Docker, `localhost` es el único destino. Los números de los pasos cuentan entonces
tres pasos, y la revisión sigue mostrando el destino. Un destino de contenedor o EC2
conserva su paso aunque sea el único, porque ahí se ajusta su tamaño.

**Crear una copia de trabajo aislada**, en la revisión final, controla si una sesión bare de Git
obtiene una copia de trabajo separada o usa directamente el directorio seleccionado. Está
activada de forma predeterminada para las copias de trabajo principales y desactivada para los árboles de trabajo vinculados. Los contenedores, las VM
y los directorios simples la dejan desactivada. Las revisiones del terminal y de la web ofrecen
esta opción. Abrir un espacio de trabajo vacío no crea ninguna sesión.

El aprovisionamiento se ejecuta en segundo plano. La nueva fila aparece de inmediato en Sesiones, su estado cambia a medida que se completa cada etapa del inicio, y un fallo sigue visible con diagnósticos útiles. `prefix+shift+c` cancela un inicio en curso sin bloquear el resto del tablero.

Las elecciones de CPU, memoria y directorios adjuntos de cada sesión se guardan en la base de datos de estado de Mjolnir, no en `config.toml`. La configuración del contenedor usa la misma asignación que Nueva sesión, Reanudar y Mover: CPU enteras y memoria en GiB. Al guardar se valida el tamaño; la admisión en el host se ejecuta cuando se crea el siguiente contenedor. Hasta entonces, un contenedor en ejecución sigue contando con el tamaño aplicado. Los cambios del contenedor hechos más tarde mediante la paleta de comandos (`prefix+:`) → **Configuración del contenedor** surten efecto la próxima vez que se cree ese contenedor.

## Trabajar, poner en cola y cancelar

Escribe en Prompt y pulsa `Enter`. Si el harness ya está respondiendo, otro prompt enviado se une a la cola duradera de esa sesión. La cola continúa en orden incluso después de que se desconecten todos los clientes de terminal y de navegador.

La interfaz del prompt también entiende:

- `!command` para ejecutar `bash -lc` de forma independiente dentro del espacio de trabajo de la sesión.
- `/config` para abrir un cuadro de diálogo de configuración que enumera las opciones configurables por el usuario
  que anuncia el harness activo. La política de permisos del destino controla las opciones
  de permisos; usa `/plan` e `/implement` para entrar en Plan o salir de él. `/config <key>` abre los valores de esa opción, mientras que
  `/config <key> <value>` aplica uno directamente. Un cambio enviado durante un
  turno se pone en cola con el resto del trabajo.
- `/model` y `/effort` para cambiar la configuración del harness. Un cambio enviado durante un turno se pone en cola con el resto del trabajo.
- `/fast`, `/plan` e `/implement` cuando el harness activo expone el modo correspondiente.
- `/review` para una revisión previa al push del trabajo con commit; consulta [Revisión de código](/es/turn-review/).
- Los comandos de barra que anuncia el agente, que aparecen en el autocompletado junto a los comandos locales de Mjolnir.

Pulsa `Esc` para cancelar el turno activo del agente o el comando de shell. Esto no detiene el worker, no elimina los prompts en cola ni desconecta el cliente. Un prompt que sigue esperando para unirse al turno en curso permanece en cola y se ejecuta a continuación, así que `Esc` también es la forma de dejar de esperar una llamada a herramienta larga. Usa `prefix+shift+c` solo para una operación del ciclo de vida, como el inicio, la reanudación o la detención.

### Cuando un turno se queda en silencio

Normalmente, un turno termina cuando el harness responde. Si el proceso del puente del harness termina, su conexión se cierra o el worker se reinicia, Mjolnir informa de un turno fallido en cuestión de segundos, con el motivo en `mj wait` y en la transcripción. Los límites opcionales de bloqueo y la clasificación de turnos habilitada con clave también pueden terminar el turno al que Mjolnir hace seguimiento, como se describe a continuación.

El silencio es distinto. Un turno puede no enviar nada durante mucho tiempo y estar perfectamente sano, porque una compilación de veinte minutos no produce tráfico de protocolo. Salvo que el clasificador de turnos identifique con confianza una solicitud de tu respuesta, Mjolnir informa del silencio y te deja la decisión. Cuando un turno en curso lleva un minuto sin actividad, `mj sessions --session <id>` muestra `running, no harness activity for about N minutes`, `mj wait` dice lo mismo en su mensaje de tiempo de espera agotado, y la fila de la sesión en las interfaces del terminal y web muestra un reloj `Quiet` junto a los relojes del turno y del paso. Si decides que el turno no va a volver, termínalo con `mj interrupt-turn` o `Esc`.

En ocasiones, un adaptador puede escribir su mensaje final y hacer commit, y luego no enviar la respuesta que cierra el turno. Tras un silencio largo, cuando ya no hay nada en ejecución y la última respuesta parece un informe de devolución, el clasificador Jev (ver más abajo) puede terminar el turno al que se hace seguimiento. La conexión con el harness sigue abierta, así que una respuesta tardía todavía puede aparecer en la transcripción. La opción `MJ_TURN_STALL_TIMEOUT_MS` hace fallar un turno con el motivo `harness_inactive` tras el silencio configurado. Está desactivada de forma predeterminada porque también termina turnos sanos que simplemente son lentos.

Mjolnir pide a **Jev**, un clasificador alojado, que lea algunas cosas difíciles de saber solo a partir del harness: si el agente te está esperando, si se está deteniendo, si volvió a hacer la misma pregunta mientras estás ausente y si un proceso en segundo plano sigue importando. Jev es el clasificador GLiDE de Fastino, al que se accede a través de un proxy gestionado por Brokk, y no necesita ninguna clave tuya. Recibe texto reciente de la conversación, así que se puede desactivar: desmarca **Configuración → Privacidad → Jev (servicio alojado)**, o establece `enabled = false` en `[jev]` en `config.toml`. Consulta [Qué sale de esta máquina](/es/security/#qué-sale-de-esta-máquina-de-forma-predeterminada).

Cuando Jev está seguro de que un turno en curso te está esperando, la sesión se marca como en espera (`mj wait` devuelve `input_required`) aunque el harness pueda seguir en ejecución. Cuando una respuesta terminada deja tareas en segundo plano en la lista, Jev decide si el agente está inactivo o espera continuar. La confianza baja, los límites de frecuencia y las solicitudes fallidas no cambian nada: la sesión mantiene su estado normal, y las solicitudes fallidas se reintentan pasado un minuto, con una espera que crece hasta cinco.

Jev también ayuda a decidir cuándo una sesión está sin actividad, es decir, cuándo su worker se puede reemplazar por una actualización, guardar en un punto de control o mover sin perder nada. Un turno, una llamada a herramienta, un mensaje en cola o un objetivo activo siempre mantienen ocupada una sesión. Cuando lo único que queda es un comando en segundo plano, como un observador inactivo o un servidor que se dejó en marcha para más tarde, un «nadie necesita esto» seguro permite que la sesión cuente como sin actividad, y el proceso se detiene con el worker. Sin una respuesta segura, cualquier trabajo en segundo plano que quede mantiene ocupada la sesión. Tus propios shells nunca se juzgan de esta forma.

Cada solicitud a Jev también se registra en `jev-decisions/` dentro del directorio de datos del daemon y de la raíz de cada worker (cuatro archivos rotativos de 8 MiB por propietario), para que puedas ver qué se envió y qué hizo Mjolnir con la respuesta. Estos archivos contienen texto de la conversación, y las entradas antiguas caducan con la rotación. Cuando Jev identifica un turno en curso como en espera de tu respuesta, la transcripción muestra: **Clasificador: Parece que el agente te está esperando. Es posible que el harness siga en ejecución.** Cuando termina un turno obsoleto, el aviso dice que el agente parecía estar terminando y que el harness puede seguir en ejecución.

## Cómo funcionan los subagentes de Mjolnir

Con la delegación de Mjolnir activada, una sesión principal usa `spawn_worker` de `mj-agents` para
iniciar una sesión hija. Cuando ambos tipos de tarea están configurados, `straightforward` es para
trabajo acotado con un camino claro y `subtle` para trabajo que requiere más criterio;
con solo el tipo sencillo configurado, la herramienta no tiene argumento de tipo de tarea.
`spawn_worker` devuelve un ID de hija y `report_dir`; `list_agents` muestra el estado,
incluidos los fallos de inicio. Una hija termina su encargo con un informe de devolución;
las pruebas más extensas van en su directorio de informes. Usa `fetch` para listar o copiar
archivos y directorios del destino de una hija, y `close` cuando ya no necesites
la hija.

`send_message` puede entregar a un destinatario ocupado en el siguiente límite entre llamadas a herramientas en
los harness compatibles; si no, pone un turno en cola. Despierta a los destinatarios inactivos y
reinicia las hijas en reposo. Codex con la API de DeepSeek recibe los mensajes después del
turno actual. Claude Code, Codex, DSH, OpenCode y Antigravity admiten las
herramientas de delegación de Mjolnir; las herramientas disponibles dependen del rol y de la
configuración de la sesión. Consulta [Perfiles](/es/profiles/) para la configuración.

## Acciones de la sesión

El botón **⋯** de una fila de sesión, `.` en el panel Sesiones y `prefix+.`
abren el menú de acciones de la sesión. El menú agrupa sus acciones bajo separadores:

- **Contenido**: **Archivos modificados** enumera los archivos que ha cambiado la copia de trabajo de la sesión,
  con la rama y su distancia respecto al upstream.
- **Organizar**: **Renombrar…**, **Fijar…** y **Dejar de fijar**.
- **Ciclo de vida**: **Configuración del contenedor** (solo sesiones en contenedor), **Mover…**,
  **Suspender…** y **Reiniciar**.
- Después de un separador simple: **Destruir…**.

Un botón **Copiar el ID de la sesión** está en la esquina superior derecha del menú.

El menú omite las acciones que no se aplican a la sesión. Una acción
que se aplica pero todavía no se puede ejecutar se queda en el menú, atenuada, con el motivo.

**Copiar el ID de la sesión** pone el ID completo de la sesión en el portapapeles, para comandos
como `mj wait --session <id>`. La barra inferior confirma la copia con los ocho
primeros caracteres del ID.

Hacer clic derecho en una fila de sesión del terminal abre un pequeño menú junto al puntero,
para la sesión de esa fila y sin mover la selección:

- **Descartar la notificación**, atenuada mientras la sesión no tiene nada que descartar.
- **Copiar el ID de la sesión**, la misma copia que arriba.
- **Crear una sesión con esta configuración** inicia de inmediato una nueva sesión de nivel superior,
  sin cuadro de diálogo, con el perfil, el entorno de ejecución, el espacio de trabajo, el proyecto,
  los directorios adjuntos, las opciones de delegación y el reemplazo del modelo del oráculo, la configuración de revisión, las exclusiones de GitHub
  y de memoria del proyecto y el tamaño del contenedor de la sesión. Deja atrás el
  título, la conversación, el vínculo con la sesión principal y cualquier árbol de trabajo gestionado, para el que
  pide uno nuevo. No se copia un modelo ni un esfuerzo elegidos dentro de la sesión;
  los proporciona el perfil. Si el perfil o el espacio de trabajo ya no se pueden
  usar, la nueva sesión toma otro y la barra inferior lo indica. Si el
  entorno de ejecución o el proyecto ya no se pueden usar, se abre en su lugar el asistente de nueva sesión.

Hacer clic derecho en una pestaña de espacio de trabajo abre **Borrar las notificaciones** junto al puntero.
Descarta cada notificación descartable de ese espacio de trabajo, incluidas las de las
sesiones de subagentes; el elemento está desactivado cuando no hay nada que descartar.
Los errores y los formularios no tienen nada que descartar y siguen marcados, y la barra
de avisos informa de cualquier descarte que el daemon rechace.

## Desconectar y volver a conectar

`prefix+q` desconecta el cliente de terminal actual. Los turnos activos, los comandos de shell y los prompts en cola siguen ejecutándose bajo el daemon.

Ejecuta `mj` de nuevo para volver a conectarte. Mjolnir selecciona el espacio de trabajo y abre la sesión cuyo agente habló más recientemente. También puedes volver a conectarte mediante el [visor web](/es/web-viewer/) autenticado.

Mientras el terminal indica **Abriendo la sesión**, `Esc` cancela esa conexión,
seleccionar otra sesión cambia de inmediato y `prefix+q` sigue saliendo.
La apertura agota su tiempo de espera a los 15 segundos. Una apertura fallida o cancelada queda suspendida;
pulsa `Enter` sobre la sesión en Sesiones para reintentarlo. Cancelar la conexión deja
el agente en ejecución.

Una sesión cuyo destino falló nunca se abre por sí sola: la selección al iniciar
la omite, y seleccionarla muestra una banda **Sesión fallida** con el error
registrado en lugar de una conexión que no puede terminar. `Enter` sobre ella pregunta si
leer su transcripción o recuperarla, y **Destruir la sesión** la elimina. Un aviso del
daemon sobre una sesión de otro espacio de trabajo empieza con el nombre de ese espacio de trabajo,
y **Mensajes recientes** de la paleta conserva el texto completo de cada
aviso, ajustado, para que un fallo largo se pueda leer después de que la barra inferior lo haya cortado.

Los borradores se guardan en segundo plano. Si el daemon no confirma un guardado en
15 segundos, Mjolnir informa de la incertidumbre y permite salir. Una advertencia de guardado
de borrador sin confirmar sigue visible después de cerrar el terminal; vuelve a conectarte para
comprobar el estado guardado.

Detener el daemon es distinto de desconectarse:

```sh
mj daemon stop
```

El daemon se apaga de forma ordenada, pero los workers desconectados siguen en ejecución. Volver a iniciar `mj` vuelve a conectar el controlador.

## Puntos de control

Las sesiones en ejecución publican puntos de control incrementales en vivo en el almacén local `session-mirrors/` del daemon al conectar el worker, terminar un turno, cambiar una referencia o commit de Git, recibir un aviso de interrupción de EC2 Spot y suspender explícitamente. El trabajo posterior al último espejo publicado todavía puede perderse si desaparece el destino. Suspender guarda un punto de control verificado antes de liberar el entorno. Los puntos de control conservan el estado de Git: ramas, etiquetas, stashes, commits, cambios preparados y sin preparar en archivos con seguimiento y árboles de trabajo vinculados dentro de la copia. Los archivos sin seguimiento se pierden salvo que primero se les haga `git add`. Los archivos ignorados por Git nunca se conservan.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contiene archivos temporales grandes, evidencias y recibos. Está excluido de Git y de los espejos de puntos de control del daemon. Mover a otra máquina lo transfiere directamente; Suspender lo descarta después de la confirmación para descartar keep.

En destinos EC2 Spot, `.mj/keep` se sincroniza con S3 de forma predeterminada; en otros destinos EC2, actívala con `keep_s3 = true` (la opción de configuración del destino EC2; Automático la activa en Spot) o `mj ec2 create --keep-s3`. El bucket predeterminado, `mj-keep-<account-id>-<region>`, se crea cuando se necesita, con acceso público bloqueado, cifrado predeterminado AES-256, versionado desactivado y una regla que cancela las cargas multiparte incompletas tras un día. Cámbialo con `keep_bucket = "s3://bucket[/prefix]"` o `--keep-bucket s3://bucket[/prefix]`; usa `keep_bucket = "off"` o `--keep-bucket off` para desactivar la sincronización, incluso en Spot.

El daemon firma previamente URL de corta duración con sus credenciales de AWS y las envía por el relay SSH; no se requiere un rol de IAM para la instancia. El worker carga los archivos modificados directamente a S3 al conectar el worker, terminar un turno, cambiar una referencia o commit de Git y recibir un aviso de interrupción Spot, con cargas multiparte por encima de 16 MiB; el daemon completa esas cargas y elimina las claves borradas. Tras la pérdida del host EC2, el reemplazo automático o `mj resume` en cualquier destino descarga los archivos guardados y verifica su SHA-256 antes de iniciar el worker. Si falla la descarga o la verificación, Reanudar se interrumpe antes de iniciar el worker, impidiendo que un directorio vacío sobrescriba S3. La barrera por pérdida de Spot conserva el prefijo; Suspender o Destruir intencionalmente, o Mover a un destino sin la misma configuración de keep en S3, elimina el prefijo de la sesión y las cargas multiparte incompletas.

Mjolnir verifica el archivo byte a byte con el SHA-256 del destino y verifica su manifiesto interno y los hashes de la carga útil antes de usarlo. Las credenciales y los tokens de GitHub activos no se escriben en los puntos de control.

## Suspender con seguridad

Selecciona una sesión activa, pulsa `prefix+:` y elige **Suspender la sesión**. Suspender una sesión:

1. Congela el despacho en un límite seguro.
2. Captura y verifica un archivo de recuperación actual.
3. Detiene sus subagentes de Mjolnir, si tiene alguno (ver más abajo).
4. Termina el grupo de procesos propietario o el worker remoto.
5. Retira el clon gestionado, el contenedor o la instancia de la sesión solo después de que el worker se haya detenido.
6. Deja disponibles el registro de la sesión y el archivo verificado para reanudarla.

Si la creación o la verificación del punto de control falla, la suspensión rechaza el desmontaje e
informa del fallo. La sesión y sus subagentes siguen en ejecución. Reintenta la
suspensión después de resolverlo. Cuando el propio punto de control no puede completarse (por
ejemplo, porque el destino o el repositorio están dañados), elige **Suspender sin
punto de control…** (`mj suspend --without-checkpoint`). La confirmación muestra la
antigüedad del punto de control anterior al que volverá Reanudar, o advierte cuando no
existe ningún punto de control previo, en cuyo caso la sesión no se puede reanudar. Detenerse sin un
punto de control libera el entorno en la medida de lo posible e informa de los recursos
inaccesibles como advertencias.

### Subagentes en reposo

Un subagente se ejecuta en el destino de su sesión principal. En un contenedor, cada subagente
activo ocupa cientos de procesos e hilos frente al límite de procesos del contenedor,
incluso cuando solo está esperando. Por eso, cuando termina el turno de un subagente
y ya se ha informado a su sesión principal, Mjolnir lo pone en reposo:

- Su worker y su harness se detienen, así que no ocupa ningún proceso de harness. Ponerlo en reposo
  detiene el harness y los procesos que dependen de él; un proceso que el agente inició
  desacoplado, por ejemplo con `setsid`, no forma parte de ese árbol y puede seguir
  ejecutándose. Por eso, cuando termina el turno de un subagente, su worker observa qué
  procesos puede encontrar en el árbol de procesos del worker o con la marca de esta
  sesión, y qué contiene el árbol de trabajo, antes de publicar el resultado
  del turno. Ambas cosas se leen juntas, y los datos forman parte del registro
  del resultado, así que el informe que recibe la sesión principal los enumera como observación
  de Mjolnir, antes del propio texto de la hija, y nada los espera
  después. Un proceso fuera de ese ámbito, como un trabajo iniciado con
  `env -i setsid` cuyo shell de lanzamiento ya terminó, no se ve. La observación
  no tiene límite de tiempo: el siguiente turno del subagente empieza después de ella.
  Solo termina antes si el harness se detiene o termina, y entonces el resultado indica que los
  datos no están disponibles y por qué. Un turno registrado por un worker más antiguo no tiene
  datos, y el informe lo indica. `list_agents` muestra las mismas líneas en
  `facts`.
- Su conversación, su informe y los archivos de su destino se conservan. Su fila
  muestra el símbolo de inactividad e indica «En reposo». El mensaje de informe que recibe la sesión principal
  y `list_agents` lo muestran como terminado, con `"parked": true`.
- Mjolnir pone en reposo un subagente solo cuando no hay nada en cola para él. Un subagente
  al que Mjolnir recordó que devolviera su informe se pone en reposo cuando termina el turno
  del recordatorio.
- Cuando la sesión principal le envía un mensaje con `send_message`, Mjolnir lo vuelve a iniciar en
  el mismo lugar, espera a que su harness haya cargado su conversación y luego
  entrega la entrada. Eso puede tardar decenas de segundos. Si el inicio falla, el
  subagente sigue en reposo y se informa a la sesión principal de qué falló para que pueda volver a
  intentarlo.
- Si ponerlo en reposo falla, el subagente sigue activo y el fallo se registra.

Una sesión puede tener como máximo `max_concurrent` subagentes activos (consulta la
[configuración de los subagentes](/es/configuration/#subagentes-subagents)). Un
subagente cuenta mientras ocupa procesos, esté inactivo o no; un subagente en reposo, detenido o
fallido no cuenta. Un `spawn`, o un `send_message` que iniciaría un
subagente en reposo, se rechaza por encima del límite. El rechazo enumera los
subagentes activos con su estado e indica que un subagente libera su plaza cuando
devuelve su informe o se cierra.

Cuando un subagente no puede iniciarse porque su contenedor se quedó sin plazas de procesos,
se le dice claramente a la sesión principal, con `pids.current` y
`pids.max` del contenedor cuando Mjolnir puede leerlos, y se le pide que cierre los subagentes que ya
no necesita.

Cerrar un subagente en reposo no lo inicia: termina igual que cerrar
uno inactivo, y `list_agents` lo indica entonces como `"stopped"`.

### Los subagentes y la suspensión

Una sesión que usa los subagentes de Mjolnir recibe el trabajo de cada hija como el
informe que esta devuelve. Suspender la sesión suspende solo la propia
sesión:

- Cada subagente activo se detiene y se elimina, sin una copia de recuperación
  propia. Primero se agrega su conversación al índice del historial, así que
  `mj sessions --session <child-id>` la sigue encontrando.
- Mientras un subagente se detiene, su fila y su conversación indican «Detención».
- Un subagente que ya devolvió su informe, o que está en reposo, se
  detiene sin advertencia, porque su informe ya llegó a la sesión. Un
  subagente en reposo no se inicia primero.
- Cuando un subagente todavía no ha devuelto su informe, Mjolnir lo indica: «2 subagentes
  no han devuelto su informe; la suspensión los detiene». El terminal y el visor
  web piden confirmación primero cuando pueden ver un subagente que sigue
  trabajando; el terminal nombra hasta tres de ellos y luego cuenta el resto
  («Los subagentes "Alpha", "Bravo", "Charlie" y 2 más no han devuelto
  su informe»). `mj suspend` muestra la advertencia cuando se acepta la suspensión, y
  la API la devuelve en su respuesta.
- Los subagentes solo se detienen después de verificar la copia de recuperación de la sesión, así que
  una suspensión que falla antes de ese punto los deja en ejecución.
- Un subagente que no se puede detener normalmente, por ejemplo porque no se puede
  contactar con su destino, se elimina de todos modos. Nunca hace fallar la suspensión
  de la sesión.

Cuando la sesión se reanuda, una línea de su conversación enumera los subagentes
que detuvo la suspensión, y a su agente se le informa en su primer prompt: qué
subagentes se detuvieron, en qué trabajaba cada uno, si cada uno había devuelto
su informe y que el trabajo no devuelto se perdió. El agente puede volver a iniciarlos
con `spawn` si todavía necesita ese trabajo. Al agente se le informa una sola vez; si la
sesión se vuelve a suspender antes de su siguiente prompt, no se le vuelve a informar. Si una
suspensión o un descarte falla después de haber detenido subagentes y la sesión sigue
en ejecución, se informa de inmediato a la sesión de la misma forma, sin esperar
a una reanudación.

**Destruir la sesión…** es una acción irreversible aparte en las interfaces del terminal y
web. Elimina el entorno, la copia de trabajo gestionada y el archivo de recuperación,
así que el trabajo del que no se hizo push ni se exportó se pierde. La conversación se archiva,
no se elimina: `mj sessions --session <id>` muestra entonces la sesión como `archived`,
y `mj resume --history <id>` inicia una nueva sesión a partir de su conversación (consulta
[Historial de sesiones](#historial-de-sesiones)).
Los nuevos clones gestionados no tienen ninguna rama
en el repositorio de origen; sus ramas solo sobreviven en un remoto publicado o en
el archivo de recuperación. Los árboles de trabajo vinculados más antiguos conservan su rama gestionada de forma predeterminada
y ofrecen la opción de eliminarla.

**Interrumpir el turno** deja el entorno disponible para más prompts.
En las sesiones de Codex, interrumpir un turno detiene el agente, pero un comando de shell que el
turno estaba ejecutando puede seguir ejecutándose hasta que termine por sí solo. Codex no enumera
ese comando como tarea en segundo plano, así que `mj stop-task` tampoco puede detenerlo
([openai/codex#42717](https://github.com/openai/codex/issues/42717)).
**Cerrar el panel** solo cierra un visor; no interrumpe ni suspende una sesión.

## Reanudar en un destino nuevo

`prefix+g` y el botón **Abrir** abren el cuadro de diálogo de sesiones sobre las sesiones
en ejecución. Pulsa `→` una vez para ir a la pestaña **Suspendidas**, que enumera todas las sesiones de
Mjolnir que no están activas, incluidos los registros que un proveedor archivó previamente.
Los metadatos de archivo del proveedor se muestran en solo lectura. Pulsar Enter sobre una fila abre el
asistente de reanudación, que te permite:

- conservar el perfil original o elegir otro perfil de harness;
- elegir un destino compatible y ajustar sus recursos (cuando solo un destino
  es adecuado para la sesión y no tiene tamaño que ajustar, el asistente lo elige y
  se salta ese paso);
- revisar o actualizar los orígenes de los repositorios si el historial de Git archivado ya no existe en el origen configurado;
- conservar la cola de prompts pendientes o descartarla antes del inicio.

Reanudar aprovisiona un destino nuevo y restaura el archivo verificado; no revive en el mismo lugar un contenedor o una instancia obsoletos. El asistente comprueba la compatibilidad del destino antes del aprovisionamiento.

Una sesión de contenedor reanudada se ejecuta con la imagen que el destino de llegada daría hoy a una nueva sesión de su proyecto: la imagen del proyecto para esa plataforma cuando hay una asignada; si no, el `image` del destino; y si no, la imagen de sesión predeterminada. No conserva la imagen con la que se creó, ni siquiera en el mismo destino. Las herramientas que necesita un proyecto proceden de su [receta](/es/project-environments/), que se vuelve a ejecutar sobre la imagen en la que acabe la sesión; nada de lo instalado a mano dentro del contenedor antiguo se traslada.

Se admite la reanudación con otro harness. Cuando el nuevo perfil usa otro harness, Mjolnir condensa la transcripción canónica en un traspaso de tamaño limitado. El estado del repositorio y la conversación visible sobreviven, pero los detalles de implementación privados del harness no se convierten en historial portable.

### Reanudar desde un script

```text
mj resume --session <id> [--profile <id>] [--target <id>] [--queue start|discard]
mj wait --session <id>
```

`mj resume` ejecuta la misma operación que el asistente, sin él. El propio
registro de la sesión proporciona el perfil y el destino cuando el comando no indica ninguno, así que
cerrar una sesión después de capturarla y continuarla más tarde se puede automatizar con un script:
`mj suspend --session <id>` y luego `mj resume --session <id>` cuando quieras
recuperarla. El comando responde en cuanto el daemon ha tomado la sesión; `mj wait`
se bloquea mientras se ejecuta la reanudación e informa del motivo si falla. Después,
`mj set-config`, `mj prompt` y `mj message` funcionan como en cualquier sesión activa. La misma
operación es `POST /api/v1/sessions/{id}/resume` en la
[API HTTP](/es/api-reference/#reanudar-una-sesión-suspendida).

Para probar la recuperación nativa de una sesión seleccionada, usa **Reiniciar el agente** en
la paleta de comandos del terminal, o suspende y reanuda esa sesión con los
comandos anteriores. Esto detiene su worker e inicia uno nuevo, que intenta
volver a cargar la sesión nativa registrada. En las sesiones de contenedor, **Reiniciar el agente**
siempre conserva el contenedor actual y
su sistema de archivos, incluidos los archivos del espacio de trabajo, las cachés y las herramientas instaladas manualmente.
Los cambios en los valores predeterminados de la imagen, los directorios adjuntos o el tamaño nunca convierten Reiniciar en un reemplazo del
contenedor. Los directorios adjuntos y el tamaño guardados se aplican cuando se crea
explícitamente un entorno nuevo.

Elige **Actualizar el contenedor y reiniciar…** en el menú de la sesión, o la alternativa
del cuadro de diálogo Reiniciar, para seleccionar una imagen más reciente. La confirmación muestra ambas imágenes
y explica que los montajes del espacio de trabajo y de la caché se vuelven a conectar, mientras que el estado de la
capa escribible, como los paquetes instalados manualmente, puede perderse. Un punto de control no
conserva todo el entorno. Un worker ocupado termina el trabajo aceptado antes de que empiece la
actualización. Las actualizaciones pendientes sobreviven al reemplazo del daemon y se pueden cancelar
antes de que empiece el reemplazo. Las disposiciones de almacenamiento no compatibles fallan antes de detener el
worker. Consulta [Contenedores](/es/containers/) para el límite de lo que se conserva.

Reiniciar solo el daemon de Mjolnir deja
en ejecución los workers desconectados y no pone a prueba la recarga nativa. Si Codex o
Claude informan de que falta una sesión nativa que nunca recibió un prompt, Mjolnir lo advierte
y abre una nueva sesión nativa vacía con el mismo ID de sesión de Mjolnir. Una
sesión nativa con uso registrado no se reemplaza de esta forma. Para atribuir los
workers durante un diagnóstico, los workers lanzados por las versiones actuales de Mjolnir
llevan su `MJ_INSTANCE` propietario en el entorno del proceso; los workers lanzados
antes de que se agregara esa marca la adquieren tras un reinicio de sesión compatible.

### Reanudar una sesión local en un contenedor

Una sesión que ejecuta el agente en un directorio de esta máquina puede reanudarse en un
destino aislado cuando ese directorio es una copia de trabajo de Git completa con un remoto
de red. Elegir un destino así muestra lo que hará el traslado antes de detener
nada, y te pide que lo confirmes:

- qué remoto se clona, en qué rama continúa la sesión y adónde irá
  `git push`;
- cuántos commits aún no están en el remoto, porque viajan dentro del
  punto de control;
- los cambios preparados y sin preparar en los archivos con seguimiento, que viajan con ese estado de Git;
- que los archivos sin seguimiento y los archivos ignorados por Git no se conservan;
- si la copia de trabajo se queda en esta máquina.

Lo que viaja es el estado de Git de la copia de trabajo: los commits que no están en ninguna rama remota, los cambios
preparados y sin preparar en los archivos con seguimiento y los árboles de trabajo vinculados dentro de la
copia de trabajo. `$MJ_KEEP_DIR` viaja cuando la sesión se mueve a otra máquina;
la suspensión no lo guarda. Los archivos sin seguimiento se pierden salvo que primero se les haga `git add`.
Los archivos ignorados por Git —la salida de compilación, los archivos `.env`, `node_modules`— nunca se
conservan, y todo lo que está fuera de la copia de trabajo se queda atrás. Los pasos de instalación y los archivos
situados en otras partes del host no se migran. Un traslado en el mismo lugar conserva el entorno,
así que esos archivos se quedan en el disco.

La regla de la rama sigue a la copia de trabajo. Un clon gestionado llega en su rama seleccionada
o predeterminada. Una sesión abierta directamente sobre tu propia copia de trabajo llega en
la rama en la que estuviera esa copia de trabajo, y `git push` dentro del contenedor hace push de
esa rama. En el segundo caso, tu copia de trabajo se queda en esta máquina y deja de
seguir a la sesión: las ediciones hechas en el contenedor no vuelven por sí solas,
así que haz push de la rama o vuelve a mover la sesión.

Una copia de trabajo sin remoto de red no puede convertirse en un espacio de trabajo aislado. Agrega uno
(`git remote add origin <url>`) o mantén la sesión en un destino bare; el selector
indica cuál es el caso.

## Mover una sesión activa

Usa **Mover…** en el menú de acciones de la sesión cuando una sesión activa deba continuar
con otro perfil, otro destino o ambos. El traslado es una sola operación propiedad del daemon:
prepara y comprueba el destino, interrumpe el turno activo solo después de que lo
confirmes, captura un punto de control verificado y restaura la misma sesión lógica
en el destino. Como el asistente de reanudación, el asistente de traslado se salta su paso
de destino cuando solo un destino es adecuado para la sesión y no tiene tamaño que ajustar.
La revisión del traslado sigue disponible aunque se omitan ambos selectores de
destino. Sus campos Subagentes, Modelo y Esfuerzo parten de la política registrada de la
sesión. Cambiar el perfil de destino conserva esa política;
solo una edición explícita envía una sustitución.

Cuánto se reconstruye depende de lo que cambie. Cuando el destino, los directorios
adjuntos y la asignación de recursos siguen siendo los mismos, el traslado reemplaza solo
el harness, en el mismo lugar. Elegir otro destino bare en la misma máquina cuenta
como seguir igual: dos destinos bare locales, o dos destinos bare SSH con la
misma conexión, comparten una raíz de worker y un espacio de trabajo, así que la sesión conserva su
entorno, no transfiere archivos, no muestra la página **Elegir archivos** y solo
registra el nuevo destino. En el mismo lugar se conservan el contenedor o la raíz del worker bare, el
espacio de trabajo, los archivos sin seguimiento y las cachés de compilación. Un cambio de perfil
compatible también conserva el worker instalado y los archivos de la conversación nativa:
reemplaza la configuración y las credenciales del perfil, inicializa los metadatos de continuación
del relay y reinicia el harness. No sube ni restaura el archivo
de traspaso en el mismo destino. Un worker instalado más antiguo se actualiza cuando
es necesario para leer la nueva configuración de inicio. Cambiar a un harness incompatible o
recuperar un intercambio fallido restaura en su lugar el traspaso verificado. La confirmación
lo indica: «Solo se reemplazan el harness y el perfil;
se conservan el entorno y el espacio de trabajo.» Cuando el destino cambia a otra máquina u otro entorno de ejecución,
el traslado desmonta el origen y reconstruye el entorno a partir del punto de control,
lo que no migra un proceso en ejecución, los paquetes instalados, las capas del contenedor
ni los archivos fuera del espacio de trabajo declarado. Ese punto de control solo conserva el estado de Git.
Los archivos sin seguimiento y los ignorados por Git no se conservan. `$MJ_KEEP_DIR` se copia al
destino y no forma parte de un punto de control de suspensión. En ambos casos, el proceso del harness antiguo
se detiene, así que se pierde la memoria de los procesos en ejecución.

Un traslado que reconstruye el entorno detiene los subagentes de la sesión del mismo
modo que una suspensión (consulta [Los subagentes y la suspensión](#los-subagentes-y-la-suspensión)), y
la confirmación advierte cuando alguno sigue trabajando. Un traslado en el mismo lugar los mantiene
en ejecución cuando el harness de destino tiene las herramientas de subagentes de Mjolnir. Tras el
intercambio, una línea de la conversación enumera los subagentes que se conservaron, y
se indica al agente que vuelva a recoger sus informes. Si el harness de destino
de un traslado en el mismo lugar no tiene esas herramientas, el traslado se niega mientras haya un subagente
en ejecución. Un worker de origen anterior al protocolo de relay 32 no puede conservarlos, así que
el traslado los detiene, y la confirmación lo advierte.

Un traslado que reconstruye el entorno copia el espacio de trabajo con rsync, así que la
máquina que ejecuta Mjolnir, el origen y el destino necesitan rsync cada uno.
Se admiten GNU rsync y el rsync incluido en macOS (incluido openrsync).
El traslado comprueba las opciones de transferencia necesarias en cada lado antes de interrumpir
la sesión.

Si un intercambio en el mismo lugar falla, o el daemon se reinicia mientras se ejecuta, Mjolnir
no lo reintenta en el mismo lugar. Libera el entorno y deja la sesión suspendida
con su punto de control verificado, y la interfaz ofrece reintentar o reanudar con la
configuración anterior.

La confirmación del visor web y del terminal muestra el origen y el destino. Si
el perfil cambia de harness, el destino recibe el mismo traspaso acotado de la
transcripción que se usa en la reanudación con otro harness. Las opciones de destino obedecen las reglas
actuales de compatibilidad de la reanudación; las combinaciones de host y árbol de trabajo no compatibles fallan antes de
interrumpir el origen.

Los prompts en cola y los comandos de configuración se enumeran durante la confirmación.
**Descartar el trabajo en cola** es la opción predeterminada y deja el destino inactivo.
**Ejecutar el trabajo en cola** restaura las entradas en su orden original solo después de que el
destino esté listo. Un prompt activo interrumpido nunca se vuelve a reproducir
automáticamente.

Mover una sesión local a un contenedor muestra la misma vista previa y las mismas advertencias
que [reanudarla](#reanudar-una-sesión-local-en-un-contenedor): el remoto
que se clona, la rama, los commits sin push, los archivos sin commit que se
copian y si la copia de trabajo se queda atrás. `mj move` muestra esas líneas
antes de su pregunta, y también con `--yes`.

El visor mantiene fijos el tamaño de los recursos y los directorios adjuntos del espacio de trabajo
de origen. Ofrece una única confirmación explícita para borrar el tamaño de recursos
heredado y usar los valores predeterminados del destino; usa el asistente de traslado del terminal
cuando necesites cambiar el tamaño del contenedor o los directorios adjuntos.

Si el inicio en el destino falla, la sesión sigue suspendida con su punto de control
verificado y la interfaz ofrece reintentar o reanudar con la configuración anterior. Si la
admisión en la cola falla después de que el destino esté listo, se conserva el destino activo
para que los comandos aceptados no se vuelvan a reproducir en otro destino. Cerrar el
navegador o el terminal no cancela un traslado; usa explícitamente el control de cancelación
de la operación.

En Codex, el archivo incluye el hilo principal y los resultados de los agentes hijos que aparecen en su transcripción canónica, no los rollouts privados de los agentes hijos. Un agente hijo detenido no puede recibir un seguimiento después de la reanudación.

## Importar una sesión nativa de un harness

El selector de `prefix+g` también tiene una vista Importación para las sesiones creadas fuera de
Mjolnir. La importación admite sesiones rollout de Codex, Claude Code, Kimi Code, Grok
Build, Muse Code, sesiones SQLite de OpenCode, registros dsh-acp de DSH y
conversaciones de Antigravity CLI. Las sesiones de OpenCode deben haberse migrado a SQLite;
los registros del almacén de la CLI de DSH y las sesiones del IDE de Antigravity no se pueden importar. Las importaciones
de Muse conservan sus ID de sesión nativos y admiten la reubicación del espacio de trabajo. Muse
acepta una raíz de espacio de trabajo.

La vista Importación y `mj import` leen el directorio personal de cada perfil activado. Una sesión que ejecuta Mjolnir escribe su historial nativo en su propio directorio personal preparado, tanto en esta máquina como en cualquier otro destino, así que nunca aparece en la vista Importación, y el propio comando de reanudación de tu harness, como `codex resume` o `claude --resume`, tampoco la enumera. Búscala en la pestaña **Activas**, **Suspendidas** o **Archivadas**. Consulta [Historial nativo de las sesiones](/es/profiles/#historial-nativo-de-las-sesiones).

Para scripts, selecciona un UUID nativo concreto o la sesión más reciente:

```sh
mj import codex --latest --bundle myapp --title "Investigate flaky tests"
mj import claude --session <native-uuid> --bundle myapp
mj import grok --latest --bundle myapp
mj import muse --session <native-uuid> --bundle myapp
```

Las importaciones del tablero que se reanudarán en un proyecto Git bare muestran los cambios
sin commit y ofrecen una opción: **Crear una copia de trabajo aislada**. Márcala para
crear un clon gestionado limpio en `.mj/clones/<session id>` en la primera reanudación.
Los cambios del origen se quedan en la copia de trabajo original. Desmárcala para reanudar en esa
copia de trabajo original con sus archivos actuales. La importación en sí deja la copia de trabajo
sin cambios.

Cierra el harness de origen antes de importar. Si cambia la sesión durante la importación, vuelve a seleccionarla cuando se haya detenido. Las versiones de almacenamiento nativo no compatibles informan de un error en lugar de importar un historial parcial.

Los directorios editados que no son de Git o que son temporales se omiten. Una importación interactiva desde la CLI o el tablero muestra esos directorios antes de continuar. Para el uso no interactivo de la CLI, pasa `--allow-dirty` cuando la copia de trabajo tenga cambios sin commit y, cuando corresponda, `--allow-omitted-non-git`. Consulta la [referencia de la CLI](/es/cli-reference/#importar-una-sesión-nativa) para todas las opciones.

## Historial de sesiones

El Historial de sesiones de Mjolnir mantiene un índice de historial de texto completo de las sesiones de
Claude Code, Codex y otros harness. Usa el formato de índice interoperable
de [SessionWiki](https://github.com/jbellis/sessionwiki), una herramienta independiente.
La indexación está siempre activada. El único ajuste es cuánto tiempo se conserva una sesión
suspendida antes de que se elimine la copia propia de Mjolnir:

```toml
[sessionwiki]
archive_after_days = 30
```

La página Historial de sesiones de la pantalla Configuración muestra cuánto disco usan tus sesiones y,
mientras escribes un valor para **Archivar tras (días)**, una estimación de lo que ese
valor liberaría. La estimación cubre los puntos de control y las imágenes adjuntas, y
cuenta todas las sesiones suspendidas antiguas tanto si el índice ya las ha alcanzado
como si no, así que describe la política y no la siguiente pasada horaria.

### Qué se indexa y cuándo

Una sesión en ejecución se indexa a partir de la transcripción que tiene el daemon, y una suspendida
a partir de su punto de control, así que una sesión se puede buscar antes de haberse cerrado
nunca. El daemon indexa cuando se inicia, cuando una sesión llega al estado
suspendido, una vez por hora, cuando se abre Historial de sesiones y cuando se introduce texto por primera vez
en el filtro de Sesiones. La primera construcción recorre el almacén de cada herramienta y puede tardar
muchos minutos con un corpus grande. Las búsquedas siguen siendo utilizables durante la construcción y muestran
el progreso de la sincronización; la consulta actual se vuelve a ejecutar cuando termina la pasada que solicitó.
En el cuadro de diálogo del terminal, `/` o un clic llevan el foco del teclado a la búsqueda.
Lo que se guarda es la conversación: los prompts,
las respuestas del agente, los títulos de las llamadas a herramientas, el título de la sesión y el
directorio del proyecto. Los historiales nativos de Codex, Claude Code, Kimi Code, Grok
Build, Muse Code, OpenCode, DSH y Antigravity se indexan cuando Mjolnir puede
leer sus almacenes nativos. Cada instancia de Mjolnir indexa solo sus
propias sesiones, y todas comparten el nombre de herramienta `mjolnir`, así que una sola búsqueda
abarca todas las instancias:

```sh
sessionwiki search "flaky migration test"
sessionwiki list --tool mjolnir
```

La búsqueda encuentra la sesión; dos comandos leen dentro de una, que es como un agente
recorre un resultado sin cargar una transcripción completa en su contexto.
`sessionwiki grep --json "<text>" <id>` muestra una línea JSON por cada mensaje
coincidente, cada una con su índice y una ventana acotada de texto alrededor de la coincidencia.
`sessionwiki show <id> --jsonl` muestra la sesión completa como un objeto JSON por
mensaje, en orden, para que `sed` y `jq` puedan seleccionar y recortar la parte que merece la pena
leer.

### Metadatos de las sesiones en el índice

Mjolnir etiqueta cada una de sus propias sesiones indexadas con la plantilla de destino en la que se
ejecutó, el perfil de harness que usó por última vez y el tipo de harness, como
`mj-target:<target>`, `mj-profile:<profile>` y `mj-harness:<harness>`. Las
etiquetas se escriben en cada sincronización y se reemplazan cuando una sesión se mueve o cambia de
perfil, y `sessionwiki list` y `sessionwiki tags` las muestran como cualquier otra
etiqueta. Existen porque el trabajo de archivado destruye el registro propio de Mjolnir de una
sesión, así que sin ellas no quedaría nada que dijera dónde se ejecutó una sesión archivada.
La pestaña Archivadas las lee para sus columnas PERFIL y DESTINO, y Restaurar
abre con el mismo perfil y el mismo destino. Un destino que se haya eliminado después de
`config.toml` se muestra exactamente como se registró, y Restaurar recurre al
primer perfil y al primer destino.

### Buscar en el cuadro de diálogo de sesiones

En la pestaña **Activas**, el cuadro de búsqueda encuentra las sesiones en ejecución por nombre, ID y
espacio de trabajo al instante, a partir del propio estado del tablero. También busca en el
índice en segundo plano para que las demás pestañas muestren sus recuentos de coincidencias antes de que
cambies de pestaña. En las tres pestañas de historial, el índice proporciona los resultados. Con el
cuadro vacío,
cada pestaña enumera lo que enumera siempre. Con una consulta, cada pestaña enumera solo las
sesiones que devolvió el índice, en el orden en que el índice las clasificó, y cada fila
lleva el texto que coincidió con la búsqueda. Eso incluye texto que solo aparece dentro de
una transcripción, y un título o un proyecto que conozca el índice, así que se puede encontrar una sesión que recuerdas
solo por algo que se dijo en ella.

Abrir el cuadro de diálogo inicia una sincronización del índice. Su título de resultados muestra la herramienta que se está
examinando y luego una barra de progreso y recuentos de sesiones. Puedes buscar mientras se ejecuta;
la consulta actual se vuelve a ejecutar cuando termina esa sincronización, así que los mensajes recientes aparecen
sin volver a escribir. El filtro de Sesiones funciona igual: su primer texto inicia
una sincronización, con el progreso debajo de la fila de crear/abrir/filtrar. Borrar el filtro
termina ese episodio de búsqueda. Una sincronización fallida o una conexión interrumpida muestra su error
en el mismo lugar. Vuelve a abrir Historial de sesiones, o borra el filtro y vuelve a escribirlo, para intentarlo de nuevo.

Solo un índice escrito por un SessionWiki más reciente cierra el cuadro de búsqueda de Historial de sesiones
(consulta [Hacer coincidir la versión de `sessionwiki`](#hacer-coincidir-la-versión-de-sessionwiki)). Las
pestañas y la navegación por filas siguen funcionando mientras se construye el índice.

### La pestaña Archivadas

La última pestaña del cuadro de diálogo, **Archivadas**, enumera las sesiones cuya copia activa de Mjolnir ha
desaparecido pero cuya conversación sigue teniendo el índice del historial. El panel bajo
la lista muestra una vista previa de la conversación de la sesión seleccionada. El visor web tiene la
misma búsqueda, la sección Archivadas, la vista previa y el botón Restaurar.
Desplaza la vista previa con la rueda o haciendo clic y arrastrando su barra de desplazamiento.
Cuando la búsqueda tiene resultados en la transcripción, usa las flechas arriba y abajo junto al recuento
de resultados para ir al resultado anterior o siguiente; `N` y `n` también funcionan desde la lista.

### Restaurar

Pulsar Enter sobre una fila archivada, o **Restaurar** en el visor, inicia una nueva
sesión y le entrega un resumen compactado de la conversación antigua como contexto
oculto del primer prompt; es la misma compactación que usa Mjolnir cuando una sesión pasa
de un harness a otro. La nueva sesión conserva el título de la sesión archivada. Se abre
en el repositorio de origen de la antigua copia de trabajo gestionada de la sesión archivada, salvo que
indiques otro directorio de proyecto. Es una sesión nueva, no una resurrección: no hay
ningún punto de control que restaurar, así que el espacio de trabajo empieza de cero y solo se traslada la
conversación. Una sesión archivada sin ningún prompt del usuario no se puede
restaurar.

### Qué elimina y qué conserva el archivado

Con `archive_after_days = N`, el trabajo horario elimina la copia propia de Mjolnir de una
sesión suspendida con más de N días de antigüedad, pero solo después de confirmar que el índice del historial contiene
su conversación. Elimina el registro de la sesión, el archivo del punto de control y las
imágenes adjuntas de la sesión. En los clones independientes lo hace solo cuando el
punto de control verificado no tiene archivos sin commit ni stashes y se ha confirmado que cada commit
y cada referencia guardados están en el remoto de push configurado. Una rama con push se puede
archivar aunque no se haya fusionado. Un estado de publicación desconocido conserva el
punto de control. Las sesiones antiguas con árboles de trabajo vinculados conservan su rama según la
regla heredada. Una sesión con un
subagente hijo que no está listo para archivarse espera a la siguiente pasada. Deja
`archive_after_days` sin definir para conservar todas las sesiones para siempre.

### Hacer coincidir la versión de `sessionwiki`

Mjolnir lleva su propia adaptación de SessionWiki y escribe en tu índice normal de SessionWiki.
La herramienta de línea de comandos `sessionwiki` que instales debe ser de la misma versión.
SessionWiki reconstruye su caché de búsqueda cuando la versión del esquema del archivo difiere
de la que espera el programa. Tus etiquetas, notas, resúmenes y sesiones
archivadas sobreviven a una reconstrucción, pero volver a indexar tarda decenas de minutos con un corpus
grande.

Cuando un SessionWiki más antiguo escribió el índice, Mjolnir lo reconstruye con su propia
versión y muestra el progreso de la sincronización mientras termina. Un comando `sessionwiki`
anterior a 0.34.1 lo vuelve a reconstruir la próxima vez que se ejecuta, así que ambos
se turnan para volver a indexarlo todo hasta que actualices el comando. Cuando un SessionWiki
más reciente escribió el índice, Mjolnir lo deja como está y la búsqueda sigue cerrada
hasta que actualices Mjolnir.

La adaptación de esta compilación sigue el crate `brokk-sessionwiki`, versión 0.34.30. Instala la
herramienta correspondiente con:

```sh
cargo install --locked brokk-sessionwiki@0.34.30
```

Si instalaste el paquete `sessionwiki` para una compilación anterior de Mjolnir, elimínalo
primero con `cargo uninstall sessionwiki` o
`npm uninstall --global @youdie006/sessionwiki`. Ambos paquetes instalan un comando
llamado `sessionwiki`.

## Recuperar un worker huérfano

Si el host controlador falla o se pierde su estado, un worker gestionado de contenedor o EC2 puede seguir activo sin un registro de sesión correspondiente. Busca esos recursos:

```sh
mj recover scan
mj recover scan --json
```

El examen solo enumera los workers que creó esta instancia de Mjolnir. Dos instancias que comparten un host de destino, como una `--instance` de QA y tu configuración predeterminada, nunca ven los workers de la otra salvo que pases `--all-instances`, que también enumera los workers de compilaciones antiguas que no llevan marca de instancia. Adoptar o destruir uno de esos workers requiere la misma opción.

Adopta un recurso después de comprobar los ID de sesión y de destino que indica:

```sh
mj recover adopt --session <session-id> --target <target-id>
```

Solo los workers current-v1 antiguos sin marcas de propiedad necesitan `--profile` y `--bundle`. Para eliminar un huérfano en su lugar, `mj recover destroy` requiere el ID de sesión exacto dos veces: una como `--session` y otra como `--confirm`. Esa vía destruye el recurso gestionado y solo debe usarse después de verificar que no se puede recuperar.

Tras una actualización de Mjolnir, los workers activos se reemplazan en su siguiente momento sin actividad, cuando no hay ningún prompt, comando de shell ni trabajo en cola activo. Una sesión continuamente ocupada conserva su worker original hasta que se queda sin actividad o se suspende.

Continúa con [durabilidad y recuperación](/es/durability/) para las garantías de los archivos, o con [solución de problemas](/es/troubleshooting/) cuando falle un inicio, un punto de control o una reanudación.

Consulta [Uso y cuota](/es/usage-and-quota/) para los detalles del tablero y de la planificación.

## Recuperación de cuota

Cuando un turno termina al alcanzar un límite de la suscripción, Mjolnir reanuda la sesión un minuto después de que se restablezca el límite, enviando un prompt fijo que pide al agente que continúe el trabajo que ya habías solicitado. Esto también se aplica a los turnos que el agente inició por su cuenta y a las sesiones que todavía tienen trabajo en segundo plano en ejecución. Si el límite de uso detuvo un objetivo de Codex, Mjolnir reanuda el objetivo en su lugar. Un objetivo que ha agotado su propio presupuesto de tokens nunca se reanuda automáticamente; reanúdalo tú. Una nueva entrada tuya o interrumpir la sesión cancela una recuperación pendiente.

La sesión muestra **Comprobando la cuota** mientras Mjolnir calcula la hora de reinicio. La recuperación de cuota depende del clasificador Jev para reconocer una detención por cuota, así que sigue el interruptor **Configuración → Privacidad → Jev (servicio alojado)**: con `[jev] enabled = false` no se ejecuta. Omite las sesiones hijas. Los workers anteriores al protocolo de relay 25 no se recuperan automáticamente hasta que se reemplazan.

La acción de API `set-container-settings` acepta `resource_allocation`, por ejemplo
`{"kind":"container","cpus":4,"memory_bytes":8589934592}`, junto con `session_id`
y `mounts`. Los antiguos campos de cadena `cpus` y `memory` se rechazan.
