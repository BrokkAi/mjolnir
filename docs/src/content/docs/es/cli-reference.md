---
title: Referencia de la CLI
description: Comandos públicos de mj para el tablero, la configuración inicial, el diagnóstico, el inicio de sesión, la importación, los puntos de control, el control del daemon y la recuperación.
sourceHash: "e8736811f42c"
---

Ejecutar `mj` sin subcomando inicia el daemon por usuario cuando hace falta y abre el tablero en el terminal. Si no existe ningún espacio de trabajo, crea uno con el nombre del directorio actual y lo deja listo para una nueva sesión explícita. En caso contrario, abre el espacio de trabajo solicitado o el que se abrió más recientemente. La interfaz del terminal necesita al menos 60 columnas, y 80 para que la barra lateral Sesiones se sitúe junto a la conversación.

```text
mj [--instance <name>] [--workspace <name>] [command]
```

`mj --workspace <name>` sin comando abre el tablero en ese espacio de trabajo. Indicada antes de un comando que trabaja en un espacio de trabajo, se aplica a ese comando. No es una opción global: los comandos que trabajan en un espacio de trabajo (`mj new`, `mj acp`, `mj sessions`, `mj events`, `mj resume` y `mj import`) también aceptan `--workspace <name>` después del nombre del comando, y los demás comandos la rechazan ahí. `mj new` y `mj acp` la requieren. `mj sessions` y `mj events` muestran solo ese espacio de trabajo cuando se indica, y todos los espacios de trabajo cuando no. `mj import`, y `mj resume --history` cuando importa la sesión de otra herramienta, colocan la sesión en él y lo necesitan cuando la instancia tiene más de un espacio de trabajo.

`--instance` (`-i`, o `MJ_INSTANCE`) es global y ejecuta una copia totalmente aislada: configuración, base de datos, daemon y registros en `instances/<name>` (por ejemplo, `mj -i dev daemon status`). Los comandos ocultos de worker, broker y daemon-run son interfaces internas de implementación y se omiten aquí intencionadamente.

`--no-splash` (o `MJ_NO_SPLASH`) desactiva la pantalla de bienvenida al iniciar.

`mj acp` aparece en `mj --help`. Es el agente ACP que un programa inicia en lugar
de un harness de código, y se documenta en [Agente ACP](/es/acp-agent/).

## Abrir una interfaz

| Comando | Propósito |
| --- | --- |
| `mj` | Abrir el tablero en el terminal o conectarse a él. |
| `mj --workspace <name>` | Abrir un espacio de trabajo concreto. |
| `mj app` | Abrir la [aplicación de escritorio](/es/desktop/). Cuando no está instalada, descargar su instalador para esta versión, comprobarlo con la suma de comprobación de la versión y abrirlo. |
| `mj workspaces` | Abrir el gestor de espacios de trabajo en el tablero. |
| `mj workspaces list [--json]` | Listar los espacios de trabajo sin un terminal. |
| `mj workspaces create <name> [--json]` | Crear un espacio de trabajo, o seleccionar el que ya tiene ese nombre. |
| `mj go [--setup] [--global-default] [--path <daemon-host-path> \| <folder>]` | Abrir el tablero en una carpeta (de forma predeterminada, el directorio actual) con la cuenta y el destino que recuerda. `--setup` cambia la configuración de esa carpeta; `--global-default` también la convierte en la predeterminada para los proyectos nuevos. |
| `mj simple [<folder>]` | Abrir la última sesión Simple en ejecución de la carpeta, o iniciar una de inmediato con el agente activado predeterminado, el destino local `localhost` y una copia de trabajo aislada. Los comandos son combinaciones directas con Ctrl, sin prefijo, de modo que Ctrl+B sigue disponible para tmux. |

`mj go --path` indica una ruta de proyecto en el host del daemon y entra en conflicto con el argumento de carpeta.

Usa `prefix+q` para desconectarte del tablero sin detener el daemon ni ninguna sesión. La [interfaz del terminal](/es/terminal-surface/) documenta sus teclas; el [visor web](/es/web-viewer/) trata el acceso desde el navegador.

`mj simple` es intencionadamente más limitado que `mj go`: no muestra el
asistente de perfil, destino, proyecto ni revisión, no elige un destino remoto
ni de contenedor, y no escribe su receta fija en la configuración normal de
`mj go` de la carpeta. En el modo Simple, `ctrl+q` desconecta, `ctrl+n` inicia
otra sesión, `ctrl+g` abre la lista de sesiones y `ctrl+f1` lista todos los
comandos. Ctrl+B no es un prefijo ni un comando de Mjolnir.

## Control del daemon

```text
mj daemon status
mj daemon stop [--force] [--suspend-sessions [--discard-untracked]]
mj daemon restart
mj daemon endpoint --json [--existing]
mj daemon afk on|off|status
mj daemon fence --to <destination> [--note <text>]
mj daemon unfence
```

- `status` imprime el PID del daemon, su versión, la hora de inicio, el número de clientes conectados, el estado del visor y la decisión de telemetría (recopilación y envío, por qué están desactivados, ruta de la cola y número de eventos pendientes). Cuando el visor está listo, también imprime la URL y el código de acceso de seis dígitos; si no, informa del estado desactivado, iniciándose, detenido o de error.
- `stop` detiene de forma ordenada el daemon controlador. Los workers desconectados siguen en ejecución.
- `endpoint --json` imprime las credenciales de control locales; `--existing` se niega a iniciar un daemon. `afk` establece o informa de la ausencia del operador. `fence` detiene el daemon y marca el almacén de esta instancia como movido; `unfence` borra esa marca sin iniciarlo.
- `stop --force` se ocupa de un daemon que no responde; cuando el daemon se ejecuta en un contenedor, forzar la detención también detiene los workers dentro de ese contenedor. `--suspend-sessions` suspende primero las sesiones activas, y `--discard-untracked` permite descartar su estado sin seguimiento.
- `restart` reemplaza de forma ordenada el daemon por la compilación de Mjolnir instalada y se vuelve a conectar a los workers existentes. Se niega cuando la compilación del daemon en ejecución es más reciente que la suya; para volver a una compilación anterior, ejecuta primero `mj daemon stop`.

## Hosts e imágenes

```text
mj hosts [--host <name>] [--json]
mj image base --base <digest-ref> --platform <platform> [--user <user>] [--workdir <path>]
mj image build [--path <path>] [--bundle <id>] [--target <id>] [--name <name>] [--print]
mj image status [--path <path>] [--bundle <id>] [--target <id>]
```

`hosts` muestra las lecturas de capacidad del daemon, filtradas opcionalmente por host o por destino. `image base` imprime un Containerfile; `build` construye, publica y asigna una imagen de proyecto (`--print` solo imprime la receta), y `status` compara las imágenes publicadas con la receta actual.

## Hosts EC2 y migración del almacén

```text
mj ec2 create <instance-type> --cpus <n> --memory-gib <gib> --region <region>
mj ec2 list [--region <region>] [--aws-profile <profile>] [--json]
mj ec2 destroy <host> [--region <region>] [--aws-profile <profile>] [--force]
mj ec2 tune <host>
mj migrate <destination> [--dry-run]
```

EC2 create aprovisiona un host gestionado; `--spot` solicita un host Spot de un solo uso, y `--spot-max-price <USD/h>` establece opcionalmente un precio máximo. Sin un máximo, el límite es el precio On-Demand. Los rechazos por falta de capacidad Spot pasan al siguiente tipo y zona en orden de preferencia; un precio máximo inferior al precio Spot detiene la búsqueda, porque AWS mantiene abierta esa solicitud. Los hosts Spot no se pueden detener ni iniciar; AWS puede recuperarlos con un aviso de unos dos minutos dado con el mejor esfuerzo, y un vigilante IMDSv2 envía el punto de control en vivo y, si está habilitada, la copia keep en S3. `--auto-replace` con `--spot` también provisiona un reemplazo y reanuda las sesiones interrumpidas. List muestra los hosts gestionados y las operaciones sin terminar, destroy termina uno y elimina sus recursos, y tune vuelve a aplicar el ajuste del host. Create también acepta `--type` y `--zone`; ejecuta `mj ec2 create --help` para ver todas sus opciones. `migrate` mueve el almacén de la instancia a una dirección SSH; `--dry-run` inspecciona sin modificar los hosts.

`--keep-s3` activa la sincronización de `.mj/keep` con S3 en destinos EC2 que no son Spot (en Spot está activa por defecto). `--keep-bucket s3://bucket[/prefix]` selecciona un bucket y prefijo; `--keep-bucket off` desactiva la sincronización. Reanudar tras la pérdida del host restaura y verifica los archivos guardados antes de iniciar el worker. Consulta [contenido del punto de control y recuperación S3](/es/durability/#archivos-temporales-y-recuperación-de-ec2-s3).

## Diagnosticar la instalación

```text
mj doctor
mj doctor --json
mj doctor --smoke
mj doctor instructions --platform linux
mj doctor instructions --platform macos
```

Doctor comprueba la compatibilidad de la configuración, la autenticación de los harness, los binarios del worker, los entornos de ejecución de contenedores, los destinos SSH, los requisitos previos de AWS y la compatibilidad con Apple container. Los resultados se clasifican como listo, advertencia, corregible o no compatible.

`doctor instructions` imprime los pasos de preparación para un host Linux o macOS. Las skills de agente existentes pueden seguir usando `mj setup instructions`.

`--json` emite un array legible por máquina. `--smoke` agrega sondeos reales y desechables de descarga y ejecución cuando un destino los admite; ejecútalo después de resolver las comprobaciones corregibles habituales, porque puede descargar una imagen y aprovisionar recursos de corta duración.

## Actualizar Mjolnir

```text
mj update
mj update --json
```

Instala sin preguntar la última versión del canal desde el que se instaló este `mj`: la misma actualización que ofrece la comprobación de inicio. No reinicia nada; el siguiente comando `mj` que se conecte reemplazará el daemon en ejecución. `--json` imprime un objeto JSON con el resultado. Consulta [Mantener Mjolnir actualizado](/es/install/).

## Autenticar un perfil

```text
mj login
mj login --profile <profile-id>
mj login --profile <profile-id> --method <acp-method-id>
mj login --profile <profile-id> --cli
mj login --profile <claude-profile> --setup-token
```

El perfil solo se puede omitir cuando hay exactamente uno configurado. Mjolnir
instala o reutiliza el mismo harness fijado que usa una sesión, lo inicia como un
agente ACP y le pregunta qué métodos de autenticación anuncia. Luego ejecuta el
comando de un método `terminal`, usa una acción de terminal conocida para un
puente que solo describe una en texto (OpenCode) o completa un método del agente a
través de `authenticate` de ACP (Codex). Usa `--method` para elegir cuando se
ofrecen varios métodos, o `--cli` para omitir ACP y ejecutar el comando del
harness que se encuentra en el `PATH` exactamente como hacían las versiones
anteriores. Si el harness no anuncia ningún inicio de sesión ACP, Mjolnir también
recurre a ese inicio de sesión por línea de comandos. Un perfil que apunta a tu
propio directorio personal de OpenCode o Muse inicia sesión con esa CLI
instalada, de modo que el binario fijado nunca se ejecuta contra una base de
datos de inicio de sesión que no le pertenece. El mismo flujo está disponible
desde el tablero: Configuración → Perfiles de agente, selecciona un perfil y luego **Iniciar sesión**. Un perfil que se autentica con una
clave de API, como un perfil de DSH o un perfil de Codex con un proveedor
personalizado, no tiene inicio de sesión, y `mj login` lo rechaza. Los
controladores nativos de Windows usan la vía de inicio de sesión de la CLI; el
inicio de sesión ACP está disponible en Unix (incluido WSL). `--setup-token` es
solo para Claude: emite y guarda un token de suscripción de larga duración para
que los contenedores no compitan con el controlador por un token de renovación
OAuth que rota.

Consulta [perfiles y harness](/es/profiles/) para los directorios personales, el manejo de las credenciales y las limitaciones de los entornos de ejecución.

## Token de la GitHub App

```text
mj github-token --owner <login>
mj github-token --repo <owner>/<repository> [--repo <owner>/<repository> ...]
```

Imprime un token de instalación válido en ese momento para la GitHub App
configurada. El daemon es dueño de la caché de tokens compartida; este comando no
necesita la clave privada en el host de quien lo llama. `--owner` devuelve un
token válido para toda la instalación. Una o varias opciones `--repo` descubren
una instalación y limitan el token a esos repositorios; todos los repositorios
seleccionados deben pertenecer a la misma instalación. El comando falla
claramente cuando no hay ninguna GitHub App configurada. Trata su salida como un
secreto. Consulta [Credenciales de la GitHub App](/es/github-app/) para la
configuración y el uso en la CI.

## Importar una sesión nativa

```text
mj import <harness> (--session <uuid> | --latest) [options]
```

`<harness>` es uno de `claude`, `codex`, `kimi`, `grok`, `muse`,
`opencode`, `dsh` o `antigravity`. OpenCode importa sesiones de su base de datos
SQLite, y DSH importa registros de sesión de dsh-acp.

| Opción | Significado |
| --- | --- |
| `--session <uuid>` | Importar una sesión nativa por su ID en el harness. Incompatible con `--latest`. |
| `--latest` | Importar la sesión nativa modificada más recientemente. |
| `--profile <id>` | Perfil en cuyo directorio personal está la sesión. Solo hace falta cuando varios perfiles activados ejecutan este harness. |
| `--bundle <id>` | Asociar un bundle de repositorios configurado existente. |
| `--title <text>` | Establecer el título que se muestra en el tablero. |
| `--allow-dirty` | Continuar cuando las copias de trabajo de Git de origen tienen cambios sin commit. |
| `--allow-dirty-local` | Alias de compatibilidad de `--allow-dirty`. |
| `--allow-omitted-non-git` | Aceptar que se omitirán los directorios modificados que no son de Git o son temporales. |
| `--review <off\|push>` | Establecer el modo de revisión de la sesión importada, en lugar de los revisores globales. |
| `--reviewer MODEL[:EFFORT]` | Agregar una opción de revisor; se puede repetir hasta tres veces. Los dos puntos finales separan un esfuerzo solo para `minimal`, `low`, `medium`, `high`, `xhigh` o `max` (por ejemplo, `x:0:high` usa el modelo `x:0` y el esfuerzo `high`). Unos dos puntos al final significan que no hay esfuerzo y se eliminan, así que `foo:high:` selecciona el modelo `foo:high`. Los demás sufijos, como `:free` o `:latest`, siguen formando parte del ID del modelo. |
| `--workspace <name>` | Espacio de trabajo en el que colocar la sesión importada. Hace falta cuando la instancia tiene más de un espacio de trabajo. |

La importación no modifica la copia de trabajo de origen ni la transcripción de origen del harness. La sesión importada empieza suspendida y está disponible a través de `prefix+g`.

Ejemplos:

```sh
mj import codex --latest --bundle product
mj import claude --session 018f2d00-0000-7000-8000-000000000000 \
  --bundle product --title "Finish migration"
```

## Mover una sesión activa

```text
mj move --session <id> [--target <target-id>] [--profile <profile-id>]
        [--cpus <n> --memory-gib <gib>] [--clear-resources]
        [--queue discard|start] [--yes] [--json]
        [--dry-run] [--discard-untracked] [--abort-operation] [--skip <path>]...
        [--subagents native|mjolnir|none] [--orchestrators]
        [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
        [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
        [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
mj move-sources --session <id> [--cleanup <operation-id> --yes]
```

El traslado conserva la sesión lógica, el espacio de trabajo, la transcripción y el
estado recuperable del repositorio mientras reconstruye su entorno de ejecución.
Se requiere al menos uno de `--target`, `--profile` o el tamaño del contenedor;
un selector omitido conserva su valor actual. El destino debe superar las mismas
comprobaciones de compatibilidad que la reanudación.
Mover entre harness crea un traspaso de transcripción de tamaño limitado en lugar
de copiar el estado privado del proceso del harness.

Una suspensión, y un traslado que reconstruye el entorno, conservan solo el
estado de Git: ramas, etiquetas, stashes, commits, cambios preparados y sin
preparar en archivos con seguimiento, y árboles de trabajo vinculados dentro de
la copia de trabajo. Los archivos sin seguimiento se pierden salvo que se les
haga `git add` antes. Los archivos ignorados por Git nunca se conservan.
`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/` en la copia de trabajo) viaja con un
traslado a otra máquina y no se guarda cuando la sesión se suspende. Un
traslado in situ conserva el entorno, así que los archivos se quedan en el
disco. Suspender una copia de trabajo sin aislamiento también deja esa copia en
el disco.

De forma predeterminada, el traslado hereda el tamaño de los recursos y los
directorios adjuntos del origen. Los directorios adjuntos siguen formando parte
de la selección fija del espacio de trabajo, y `--clear-resources` descarta el
tamaño heredado en lugar de conservarlo.

El tamaño del contenedor de destino se toma, por este orden, de
`--cpus N --memory-gib G` (ambas son obligatorias a la vez), del tamaño del
origen o del tamaño recordado del host de destino; si no, de los mismos 4 CPU y
8 GiB con los que empieza `mj new`. Un origen sin tamaño —una sesión bare movida
a un contenedor— obtiene por tanto un contenedor con tamaño sin ninguna opción, y
`--clear-resources` en un destino de contenedor significa ese mismo valor
predeterminado. La confirmación imprime el tamaño de destino, de modo que el
tamaño elegido por el traslado se puede leer antes de que se ejecute. Un host
fijo (bare) conserva su propia CPU y memoria, así que las opciones de tamaño se
rechazan ahí, y `--clear-resources` es lo que permite mover a él una sesión con
tamaño.

Las opciones de tamaño por sí solas son un traslado: `mj move --session <id> --cpus 8 --memory-gib
16` redimensiona el contenedor en el destino que ya indica la sesión, sin
volver a indicar un perfil ni un destino.

`--subagents native` cambia a la delegación del harness; `--subagents mjolnir`
usa las opciones de tarea globales de `[subagents.straightforward]` y, cuando
está configurado, de `[subagents.subtle]`, o proporciona un reemplazo por sesión
para cualquiera de los dos tipos. `--subagent-straightforward M` y
`--subagent-subtle M` reemplazan de forma independiente la opción de tarea
correspondiente para esta sesión; cada tipo no especificado usa su opción
global. Cualquiera de los dos reemplazos implica Mjolnir. La opción
`--subagent-*-effort` correspondiente requiere su opción de modelo. Una política
omitida conserva el reemplazo de la sesión. `--subagents none` elimina por
completo las herramientas de delegación; todas las sesiones lo aceptan. Un
reintento de un traslado sellado conserva su política registrada; una política
explícita distinta se rechaza.

Cuando `[subagents].oracle` está configurado, todas las sesiones que poseen un
espacio de trabajo reciben automáticamente el oráculo de solo lectura,
independientemente de la política de delegación. `--subagent-oracle M`
reemplaza el modelo del oráculo para esta sesión. `--subagent-oracle-effort`
requiere `--subagent-oracle`, y `adaptive` no es válido.

Una sesión que trabaja en una copia de trabajo bare en un host SSH no puede
moverse a otra máquina. Su árbol de trabajo es la propia copia de trabajo, así
que `--target` se rechaza con `this session's working tree lives on <host>; resume it there`.
Una sesión así puede cambiar de perfil in situ, o moverse a otro destino bare
del mismo host; ese traslado es el mismo cambio de perfil in situ, que conserva
la copia de trabajo y no transfiere ningún archivo. Para continuar en otro lugar, haz push de su rama e inicia una sesión nueva
a partir de esa rama. La misma regla se aplica a `mj resume --target`.

Cuando el traslado reconstruye el entorno en otro destino, transfiere esa
instantánea de Git relativa al origen y `$MJ_KEEP_DIR` directamente del origen
al destino (pasando por el daemon solo cuando las dos máquinas no pueden llegar
la una a la otra, sin escribir la instantánea en el disco del daemon). Los
archivos sin seguimiento y los archivos ignorados por Git no se copian. Estas
opciones controlan los traslados entre destinos:

- `--dry-run` inspecciona el espacio de trabajo, informa de la ruta de
  transferencia e imprime los archivos sin seguimiento, las operaciones de Git en
  curso o los tamaños de `$MJ_KEEP_DIR`, sin mover nada.
- `--discard-untracked` da el consentimiento para descartar los archivos sin
  seguimiento al mover una copia de trabajo gestionada.
- `--abort-operation` permite continuar el traslado si hay una operación de
  Git en curso (merge, rebase, cherry-pick, revert, `am` o bisect). No se
  conserva la operación. Se guardan los cambios sin commit en los archivos con
  seguimiento y los conflictos se tratan como cambios normales.
- `--skip <path>` omite de la transferencia una ruta dentro de `$MJ_KEEP_DIR`.
  Repítela para cada ruta. Las rutas omitidas se eliminan cuando se retira un
  origen gestionado y permanecen en el disco en una copia de trabajo sin
  aislamiento.

Los orígenes de traslado heredados que conservaban versiones anteriores siguen
pudiéndose inspeccionar con `mj move-sources --session <id>` (JSON). Para
eliminar uno, pasa su ID de operación como `--cleanup <operation-id>` y confirma
con `--yes`; `--cleanup` sin `--yes` se rechaza.

Una invocación interactiva prepara el destino y pide confirmación. `--yes`
confirma la interrupción para el uso desatendido, pero no elige qué hacer con el
trabajo en cola. Si hay comandos pendientes, el uso desatendido debe pasar
`--queue discard` o `--queue start`; descartar es el valor predeterminado solo en
una confirmación interactiva. Con `start`, los comandos se aceptan en su orden
original después de que el destino esté listo. El prompt activo interrumpido
nunca se vuelve a reproducir.

La salida para personas informa del ID de la operación y del progreso de cada
fase. `--json` suprime el progreso en stdout y emite un único objeto final que
contiene el ID de la operación, el ID de la sesión, el perfil y el destino
resueltos, el resultado y cualquier indicación de recuperación. Los fallos
devuelven un estado distinto de cero. Ctrl-C solicita la cancelación al daemon;
desconectar un cliente no cancela un traslado desconectado.

## Actualizar el contenedor de una sesión

```text
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

El primer comando muestra una vista previa de la imagen actual inspeccionada,
el destino seleccionado y la advertencia de conservación. La confirmación pone en
cola una solicitud duradera; el trabajo aceptado termina antes de que empiece el
reemplazo. Se conservan los montajes del espacio de trabajo y de la caché de
compilación. Los archivos de la capa escribible, incluidos los paquetes
instalados a mano, pueden perderse. Un punto de control no conserva el entorno
completo. Las solicitudes pendientes sobreviven al reemplazo del daemon y se
pueden cancelar antes de que empiece el reemplazo. Las disposiciones de
almacenamiento no compatibles fallan antes de que se detenga el worker. La acción
normal **Reiniciar el agente** conserva el contenedor existente y su sistema de
archivos.

## Recuperar recursos sin seguimiento

```text
mj recover scan [--json] [--all-instances]
mj recover adopt --session <id> --target <id> [--resource <name>] [--profile <id>] [--bundle <id>] [--all-instances]
mj recover destroy --session <id> --target <id> [--resource <name>] --confirm <id> [--all-instances]
```

- `scan` lista los workers gestionados por Mjolnir que existen en un destino pero no figuran en el estado del controlador. De forma predeterminada, solo lista los workers que creó esta instancia de Mjolnir (el nombre de `--instance`, o una huella del directorio de datos). `--all-instances` también lista los workers creados por otras instancias y los workers de compilaciones anteriores que no llevan sello de instancia; la salida simple muestra qué instancia creó cada uno.
- `adopt` sondea un worker y lo vuelve a agregar al estado. `--profile` y `--bundle` solo hacen falta para workers current-v1 más antiguos, creados antes de que se registraran los marcadores de propiedad. Adoptar un worker de otra instancia o de una instancia desconocida requiere `--all-instances`.
- `destroy` elimina un recurso gestionado sin seguimiento. `--confirm` debe repetir el ID de sesión exacto para dificultar una eliminación accidental, y un worker de otra instancia o de una instancia desconocida se rechaza sin `--all-instances`.
- `--resource` toma el nombre de la última columna de `scan`. `destroy` necesita esta opción para eliminar un contenedor o una instancia EC2. Solo se destruye sin esta opción un worker que se ejecuta en un host SSH bare, donde no hay contenedor ni instancia EC2. Sin `--resource`, `destroy` no cambia nada y muestra el comando completo para cada contenedor o instancia que podría eliminar, de modo que una lista desactualizada de `scan` no puede hacer que elimine uno que no hayas indicado. `adopt` necesita `--resource` cuando una sesión tiene más de un contenedor o instancia EC2 en el destino, por ejemplo tras la interrupción de un traslado, o cuando el único recurso se creó o pudo haberse creado a través de otro destino. En esos casos, sin esta opción, `adopt` se detiene, enumera los nombres y no cambia nada. `adopt` comprueba qué existe cuando se ejecuta: si `scan` mostró dos recursos y uno ya no existe, `adopt` sin `--resource` actúa sobre el otro, así que indica el que quieres. `--resource` también te permite actuar sobre un worker a través de un destino distinto del que muestra `scan` para ese worker.

Examina la salida de `scan` antes de adoptar o destruir nada. Consulta la [recuperación de sesiones](/es/sessions/#recuperar-un-worker-huérfano) y la [durabilidad](/es/durability/) para las garantías relacionadas.

## Dirigir una sesión desde otro agente

```text
mj workspaces list [--json]
mj workspaces create <name> [--json]
mj new (--workspace <name> | --workspace-id <id>) [--profile <id>] [--target <id>] [--bundle <id>]
       [--project-directory <path>] [--at <sha> [--no-later-history]]
       [--branch <name>] [--base <revision>]
       [--title <text>]
       [--model <name>] [--effort <name>] [--subagents native|mjolnir|none] [--orchestrators]
       [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
       [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
       [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
       [--review <off|push>] [--reviewer MODEL[:EFFORT]]...
       [--ignore-notifications]
       [--no-project-memory] [--no-github-events] [--no-github-credentials] [--cpus <count>] [--memory-gib <GiB>]
       [--prompt-file <path>] [<prompt>|-] [--json]
mj prompt --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>]
          [--timeout <seconds>] [--return-on-input] [--json]
mj event --session <id> [--key <key>] [--wake] <text>
mj clear-queue --session <id> [--command-id <id>] [--json]
mj notices --session <id> [--json]
mj trace --session <id> [--json]
mj message --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>] [--json]
mj wait --session <id> [--turn <turn-id>] [--timeout <seconds>] [--return-on-input] [--json]
mj transcript --session <id> [--after-seq <seq>] [--limit <count>]
             [--role <role>]... [--finished-only] [--json]
mj diff --session <id> [--base <revision>] [--json] [<path>...]
mj export --session <id> [--kind patch|branch|bundle] [--branch <name>]
           [--out <path>] [--json]
mj fetch --session <id> --path <path> [--stdout | --ls] [--json]
mj sessions [--session <id>] [--all] [--workspace <name>] [--target <id>] [--host <name>] [--json]
mj suspend --session <id> [--discard-untracked] [--abort-operation]
           [--history-only] [--fix-blockers] [--without-checkpoint] [--dry-run] [--yes] [--json]
mj restart --session <id> [--json]
mj purge-untracked (--session <id> | --all) [--dry-run] [--json]
mj destroy --session <id> [--json]
mj resume (--session <id> | --history <history-id>)
          [--profile <id>] [--target <id>] [--workspace-id <id>] [--workspace <name>]
          [--queue start|discard] [--json]
mj interrupt-turn --session <id> [--json]
mj review start --session <id> [--json]
mj review status --session <id> [--json]
mj review show --session <id> [--review <id>] [--json]
mj stop-task --session <id> (<task-id> | --all) [--json]
mj api-info [--json]
mj api-token
mj events [--session <id>] [--workspace-id <id>] [--workspace <name>] [--after-seq <seq>]
mj usage --session <id> [--after-seq <seq>] [--limit <count>] [--json]
mj put-file --session <id> --path <workspace-relative path> [--overwrite] [--json] <source>|-
mj elicitations --session <id> [--json]
mj respond --session <id> --elicitation <id> [<response JSON>|-] [--response-file <path>]
mj models [--profile <id>] [--model <name> | --unrestricted] [--with-disabled] [--json]
mj quota [--profile <id>] [--refresh] [--with-disabled] [--json]
mj set-config --session <id> [--key <key> --value <value>] [--json]
mj mcp add <name> [--env KEY=VALUE]... [--env-from-env KEY[=SOURCE]]...
         [--env-from-secret KEY[=SECRET]]... -- <command> [args]...
mj mcp list [--json]
mj mcp remove <name>
mj ui pane (sessions | targets | profiles) (minimized | standard | maximized) [--json]
mj ui show <session-id> [--right | --below] [--json]
mj ui settings <path>=<value>... [--json]
```

`mj sessions` imprime el ID, el STATE y el TITLE de cada sesión, y luego una línea con sangría con su destino, su host y su perfil. El host es la máquina a la que apunta ahora el destino de la sesión. `--target <id>` lista solo las sesiones de ese destino, y `--host <name>` solo las sesiones de esa máquina; ambas usan los nombres que muestra `mj hosts`. Una flota de instancias EC2 aparece como un solo host, así que selecciona las sesiones de una flota con `--target`. Un nombre que `mj hosts` no lista falla mostrando los nombres conocidos en lugar de imprimir una lista vacía.

`mj trace --session <id>` usa el ID completo de sesión que muestra `mj sessions` para imprimir una cronología UTC finita de los eventos conservados en la base de datos, la transcripción (incluidas las herramientas), los avisos, los registros de diagnóstico locales correspondientes y el registro del worker local cuando está disponible. Las entradas de la transcripción aparecen en su hora de creación con su estado final o más reciente. Los registros locales del worker, incluidos los archivos antiguos, se leen tal cual, con un registro sin marca de tiempo por línea en el orden del archivo. Aparecen primero, con `-` en texto o sin el campo `time` en JSON. Lee la instancia local sin iniciar el daemon y no obtiene registros remotos. La salida de texto muestra una vista previa del contenido. `--json` emite un objeto JSON por línea con el cuerpo completo de las transcripciones almacenadas y `detail_error` para los detalles no disponibles. Los registros compartidos deben comenzar con `# mj-log-v2` y contener los ID exactos de sesión proporcionados por quien los escribe. El comando omite los archivos compartidos antiguos y avisa por la salida de error estándar si mencionan el ID solicitado. Los resúmenes de pérdida de registros compartidos también producen avisos por la salida de error estándar. La salida puede contener información privada. Revísala antes de compartirla.

Si el worker se reinicia durante la lectura, pueden repetirse o faltar líneas, o mezclarse datos de dos ejecuciones. Si `mj trace` detecta la rotación de los registros, muestra un aviso y omite los registros del worker. Vuelve a ejecutar el comando después del reinicio para obtener una vista actualizada.

`mj new --at <sha>` inicia el espacio de trabajo con checkout en ese ID de commit
completo en el repositorio principal del bundle, antes del primer prompt.
Requiere `--bundle`. Con `--at`, `--branch <name>` crea esa nueva rama en el
commit; sin `--branch`, HEAD queda separado. Sin `--at`, `--branch <name>`
selecciona una rama existente de la que hacer checkout en un nuevo clon aislado;
si no, el clon empieza en la rama predeterminada del remoto. `--base <revision>`
registra la base del diff para `mj diff` cuando no debe ser `--at`; su valor
predeterminado es `--at` y no mueve la copia de trabajo. Un clon local resuelve
la base en el repositorio de origen, mientras que un clon de red la resuelve a
partir del historial de Git obtenido. Una base no se puede combinar con una
sesión que se ejecuta directamente en el directorio seleccionado.

`mj new --at <sha> --no-later-history` da al espacio de trabajo el historial
completo hasta ese commit y el commit de `--base`, y nada posterior. Úsalo cuando
el agente no deba ver lo que ocurrió después de un commit, por ejemplo para
revisar una pull request tal como estaba. Consulta
[Empezar sin el historial posterior](/es/api-reference/#empezar-sin-el-historial-posterior)
para saber qué contiene el espacio de trabajo y a qué puede seguir accediendo el
agente. En ese caso, `--base` debe ser un ID de commit completo y el bundle debe
tener un solo repositorio. `mj resume` y `mj move` mantienen el límite: el
espacio de trabajo recupera solo ese historial y el propio trabajo de la sesión.

```text
mj new --workspace eval --bundle product --target builder \
  --at 0123456789abcdef0123456789abcdef01234567 --no-later-history \
  --base 89abcdef0123456789abcdef0123456789abcdef --branch review/pr-670
```

- `mj new` sin `--profile` o sin `--target` usa el valor predeterminado guardado
  para el que falta (el par que `GET /api/v1/options` indica como `default`).
  `mj new` nunca cambia ese valor predeterminado, la opción de subagente
  recordada ni lo que preselecciona el siguiente formulario de nueva sesión del
  tablero. Solo lo hacen los inicios interactivos (el tablero, `mj go`,
  `mj simple` y el formulario web o del teléfono).
- `mj new` entrega las notificaciones de la sesión de forma predeterminada. Pasa
  `--ignore-notifications` para suprimir las notificaciones de esa sesión.
- `mj new --model <name>` elige el perfil activado y utilizable que ofrece
  exactamente ese modelo con el mayor margen de cuota en relación con sus
  momentos de reinicio, y luego inicia la sesión en él. Entra en conflicto con
  `--profile`; el perfil predeterminado guardado deshace los empates de cuota. Si
  se indica `--effort`, el perfil seleccionado debe ofrecer exactamente ese
  esfuerzo para el modelo o la solicitud falla.
- `mj new --subagents native|mjolnir|none` selecciona la delegación. Cuando se
  omite, Mjolnir es el valor predeterminado. Si la delegación de Mjolnir no está
  configurada o no está disponible, la sesión usa `native` en los harness con
  delegación nativa y `none` en Antigravity, con un aviso en stderr. Un
  `--subagents mjolnir` explícito o `--orchestrators` requieren que la delegación
  de Mjolnir esté disponible.
  Un perfil de Antigravity con nombre rechaza una opción `native` explícita.
  Todos los perfiles aceptan `none`, que desactiva la delegación.
  La delegación de Mjolnir admite sesiones principales de Claude, Codex, DSH, OpenCode
  y Antigravity, y requiere una opción en `[subagents.straightforward]` o un
  reemplazo por sesión. La opción sutil es opcional. Configura las opciones
  globales en config.toml o en Configuración → Subagentes de la TUI.
  `--subagent-straightforward M` y `--subagent-subtle M` reemplazan solo el tipo
  de tarea que nombran; un tipo no especificado usa su opción global. Cualquiera
  de los dos implica `--subagents mjolnir` y no se puede combinar con `native` ni
  con `none`. Cada opción de esfuerzo requiere su opción de modelo
  correspondiente; un esfuerzo omitido usa el valor predeterminado del harness y
  `adaptive` no es válido. Las opciones retiradas `--subagent-model` y
  `--subagent-effort` fallan con la indicación de usar las cuatro opciones por
  tipo. `single-model` y `all-models` siguen rechazándose.
  Cuando ambos tipos están configurados, cada creación selecciona
  `straightforward` o `subtle`. Con solo el sencillo configurado, la herramienta
  de creación omite el campo del tipo de tarea y cada hijo usa la opción
  sencilla. Consulta los
  [tipos de tarea de los subagentes](/es/profiles/) para ver cómo reparten el
  trabajo las sesiones principales.
  Mjolnir elige por cuota un perfil activado que ofrezca su modelo y su esfuerzo.
- Cuando `[subagents].oracle` está configurado, todas las sesiones que poseen un
  espacio de trabajo reciben automáticamente el asesor de solo lectura
  disponible mediante `ask_oracle`, independientemente de la política de
  delegación o del harness. `--subagent-oracle M` reemplaza su modelo para esta
  sesión; `--subagent-oracle-effort` lo requiere, y `adaptive` no es válido.
- `mj new --review off|push` establece el modo de revisión de la sesión, en
  lugar de `[review]`. `mj import <harness>` acepta la misma opción para la
  sesión que adopta. Repite `--reviewer MODEL[:EFFORT]` hasta tres veces para elegir revisores. Consulta la
  [configuración por sesión](/es/turn-review/#configuración-por-sesión). Una lista global de revisores vacía significa que no hay revisores; elige filas o pulsa **Configurar automáticamente** en Configuración → Revisión de código.
- `mj new --no-project-memory` inicia la sesión sin memoria del proyecto: no se
  pone nada de la memoria del proyecto del espacio de trabajo en el contexto
  inicial del agente, y no se ofrece al harness ningún directorio de memoria en
  el que escribir. Sus subagentes tampoco reciben ninguna. Úsalo cuando una
  sesión deba ver solo su copia de trabajo y su prompt, como hace una ejecución
  de evaluación. Sin la opción, la sesión carga la memoria del proyecto del
  espacio de trabajo como antes. Consulta la
  [memoria del proyecto](/es/workspaces-bundles/#qué-ve-el-agente).
- `mj new --no-github-events` impide que el observador de GitHub registre la sesión
  como destino de entrega. Sus subagentes heredan la opción. Este es el único
  efecto de la opción. `[github.watch] enabled` controla la producción de eventos de GitHub con independencia de `[jev]`.
- En un destino de contenedor, `mj new` da a la sesión el mismo límite de CPU y
  memoria que seleccionan el tablero y el visor web: el último tamaño elegido
  para ese host o, si no, 4 CPU y 8 GiB. Los contenedores nuevos necesitan al
  menos 2 CPU y 4 GiB. Sobreasignar CPU produce una advertencia en stderr y el
  inicio continúa. Sobreasignar RAM también continúa con una advertencia
  para Docker y Podman, incluso en macOS. Solo los destinos `container` de Apple
  rechazan sobreasignar RAM, porque sus VM no devuelven a macOS la memoria
  liberada. La reanudación y el traslado comparten esta política.
  `--cpus <count>` y `--memory-gib <GiB>` reemplazan cualquiera de los dos. Los
  demás destinos rechazan ambas opciones.
- `--return-on-input` hace que `mj prompt` y `mj wait` vuelvan en cuanto el
  agente pide una entrada estructurada, con el resultado `input_required`.
  Responde con `mj elicitations` y `mj respond`, y luego vuelve a esperar.
- De forma predeterminada, `mj transcript` omite las entradas `tool` y
  `terminal`. Repite `--role` para seleccionar varios tipos de entrada entre
  `user`, `agent`, `thought`, `tool`, `terminal`, `plan`, `plan_proposal` y
  `system`. Para incluir todos los tipos, enumera los ocho roles; no existe una
  opción `--all-roles`. `--finished-only` selecciona los mensajes del agente
  cerrados y solo se puede combinar con `--role agent`; implica el rol `agent`
  cuando no se indica ningún rol.
- `mj events` imprime los eventos duraderos de la sesión como JSON delimitado por
  líneas y sigue los eventos nuevos hasta que lo detienes. `--after-seq`
  reproduce primero desde esa secuencia.
- `mj usage` lee el uso de tokens registrado para una sesión.
- `mj put-file` sube un archivo, o la entrada estándar con `-`, al espacio de
  trabajo de una sesión inactiva. Se niega a reemplazar un archivo salvo que
  pases `--overwrite`.
- `mj fetch` copia un archivo, o un directorio como archivo zip, desde el
  destino de una sesión a esta máquina e imprime dónde quedó. Consulta más abajo.
- `mj models` lista los modelos y los esfuerzos que ofrece un perfil, después de
  aplicar la lista de permitidos `models` del perfil; `--unrestricted` lista todo
  lo que anuncia el harness. Sin `--profile`, agrega todos los perfiles
  activados: una fila por modelo, normalizada entre proveedores, con los perfiles
  que lo ofrecen; `--with-disabled` incluye los perfiles desactivados en la
  agregación.
  Los perfiles con precio por uso
  incluyen las tarifas conocidas por millón de tokens; los modos de facturación
  por suscripción y desconocidos se etiquetan sin precios por token. El JSON
  incluye un campo `billing` y un objeto `price` o `null` para cada modelo.
- `mj hosts [--host <name>] [--json]` imprime la última lectura del daemon de la
  CPU, la memoria y el disco de cada host: una fila por host físico o flota EC2,
  con los destinos que lo comparten. Ejecútalo antes de crear una sesión en una
  máquina ocupada, o desde un script que elige un destino. `--host` acepta un
  host o uno de los nombres de sus destinos. Lee la última muestra del daemon y
  no contacta con el propio host, así que las cifras del tablero pueden diferir
  en un refresco.
- `mj quota` imprime la última lectura de cuota del daemon para cada perfil
  activado, o para uno con `--profile`: el modo de facturación, cada ventana
  notificada con lo que queda y su reinicio, y hace cuánto se obtuvo el valor. Un
  perfil cuya cuota no se puede leer indica el motivo. `--refresh` pide al daemon
  que vuelva a sondear y espera al ciclo nuevo antes de imprimir.
  `--with-disabled` incluye los perfiles desactivados y pide al daemon un sondeo
  puntual de los que no tienen lectura. El JSON lleva el informe completo de cada
  perfil para los scripts que se retiran antes de que un perfil se agote.
- `mj set-config` aplica las opciones de sesión configurables por el usuario que
  anuncia el harness, como el modelo o el esfuerzo. La política de permisos del
  destino es dueña de las opciones de permisos; usa el modo plan para entrar en
  Plan o salir de él.
  Sin `--key` y `--value`, lista las opciones que ofrece el agente de la sesión,
  con sus valores posibles.
- `mj mcp` agrega, lista o elimina los servidores MCP stdio que recibe cada
  sesión además de los propios de Mjolnir. `add` toma el comando y sus
  argumentos después de `--`, y `--env-from-secret KEY` guarda una credencial en
  `secrets.toml`. Las sesiones nuevas recogen un cambio automáticamente;
  aplícalo a una sesión en ejecución con `mj restart` o a una detenida con
  `mj resume`. Un servidor debe estar instalado en el destino de la sesión.
  Consulta los [servidores MCP](/es/profiles/#servidores-mcp).
- `mj ui` cambia lo que muestra un tablero abierto, como si hubieras pulsado las
  teclas, para que un agente al que pidas «maximiza el panel Perfiles» o
  «desactiva el aviso sonoro» pueda hacerlo por ti. `pane` establece el tamaño de un
  panel de apoyo. `show` abre una sesión en la conversación principal, o en un
  panel nuevo a su derecha o debajo. `settings` abre Configuración en la página
  del primer cambio, con todos los cambios rellenados pero sin guardar: revísalo
  y pulsa Guardar, o pulsa Esc para descartarlo. Las rutas son las claves del
  archivo de configuración unidas con puntos, como `notify.bell=false`,
  `theme=dark` o `advanced.auto_afk_minutes=30`. Un valor que se lee como JSON se
  usa como JSON, y cualquier otro como texto, y `null` borra un campo. Primero se
  comprueba la solicitud completa: una opción o un valor desconocidos se rechazan
  con el motivo, y no cambia nada. Sin ningún tablero abierto, el comando falla y
  lo indica. Una solicitud que llega mientras hay un cuadro de diálogo abierto
  espera a que se cierre.

`mj diff` imprime un diffstat de los archivos con seguimiento y una lista aparte
de los archivos sin seguimiento. Pasa una o varias rutas relativas a la raíz de
la copia de trabajo para ver un parche unificado de esos archivos con
seguimiento. El parche incluye los cambios con commit, preparados y sin
preparar. Usa `--` antes de una ruta que empiece por un guion. Usa `mj fetch`
para leer los archivos sin seguimiento.

La comparación usa la base de inicio registrada. Pasa `--base` para
comparar con otro commit o revisión de Git sin cambiar la base registrada. Una
revisión desconocida se rechaza. `--json` incluye los ID de commit resueltos de
`base` y `head`. Un resumen también incluye los archivos con seguimiento y su
número de líneas, hasta 500 rutas sin seguimiento y el recuento completo de
archivos sin seguimiento.

Cuando `head_descends_from_base` es false, el HEAD de la sesión ya no desciende
de la base, así que el diff incluye cambios del historial además del trabajo de
la sesión. En modo texto, `mj diff` lo indica en la salida de error estándar.

Cada sesión vive en un espacio de trabajo que listan el tablero y el visor web,
así que `mj new` necesita `--workspace <name>` (o `--workspace-id <id>`). Sin
ella, `mj new` falla, lista los espacios de trabajo de la instancia con su número
de sesiones e indica cómo crear uno. Una instancia nueva no tiene ningún espacio
de trabajo. Ejecuta primero `mj workspaces
create <name>`. Selecciona el espacio de trabajo cuando el nombre ya existe, así
que un script puede ejecutarlo siempre:

```sh
mj workspaces create agents
mj new --workspace agents --project-directory . "Fix the failing test"
```

El tablero en el terminal sigue dando a su primer espacio de trabajo el nombre
del directorio en el que se inició. Un almacén de una versión anterior que
contiene sesiones creadas sin espacio de trabajo las lista en un espacio de
trabajo llamado `default`.

`mj sessions` lista de forma predeterminada las sesiones de nivel superior.
Agrega `--all` para incluir los subagentes de Mjolnir.

Estos comandos ejecutan una sesión de Mjolnir como subagente: `mj new` la inicia
con un primer prompt e imprime su id, `mj wait` se bloquea hasta que termina el
turno e imprime el resultado, el tiempo transcurrido, el número de llamadas a
herramientas y el mensaje final del agente, y `mj prompt` hace ambas cosas para
el siguiente prompt. Un prompt se toma del argumento posicional, de
`--prompt-file` o de la entrada estándar cuando el argumento es `-`;
`mj message` toma su texto de la misma manera.

Cada comando tiene un único comportamiento: `mj prompt` siempre espera, y
`mj message` nunca lo hace.

`mj prompt --session <id> <text>` envía el texto como tu prompt y espera a que
termine ese turno. Antes de esperar, imprime `turn N` en la salida de error
estándar, así que si la espera se corta puedes continuar con
`mj wait --session <id> --turn N`. Con `--json`, la salida estándar contiene solo
el resultado de la espera. `--command-id <id>` hace que el envío se pueda
reintentar con seguridad: después de una respuesta ambigua, ejecuta el mismo
comando con el mismo ID y obtendrás el mismo turno, no un segundo prompt. La
opción retirada `--wait` se sigue aceptando y no cambia nada. Como un prompt
enviado así se lee exactamente igual que uno tuyo, `mj prompt` se niega a
ejecutarse dentro de una sesión (cuando `MJ_SESSION_ID` está definida); un agente
envía con `mj message` y sigue con `mj wait`.

`mj message --session <id> <text>` envía y vuelve. Desde tu propio shell
(sin `MJ_SESSION_ID` definida), envía el texto como tu prompt, igual que
`mj prompt`: la sesión inicia un turno con él, lo incorpora al turno en curso o
lo pone en cola. Imprime `turn N`; sigue con
`mj wait --session <id> --turn N` cuando quieras el resultado. `--command-id <id>`
hace que se pueda reintentar con seguridad de la misma manera. Dentro de una
sesión (con `MJ_SESSION_ID` definida), `mj message` envía un mensaje a otra
sesión de nivel superior, o a uno de los propios subagentes de quien llama. Los
mensajes de las sesiones muestran el título y el ID completo del remitente, con
una instrucción para responder, y `--command-id` identifica el mensaje entre
reintentos.

La primera línea de una espera indica cómo terminó el turno con las mismas
palabras que `mj sessions --session <id>`, por ejemplo
`turn finished (completed, end of turn) in 5.3s · 4 tool calls` o
`turn error (failed: harness inactive) in 30.3s`. El número de llamadas a
herramientas aparece cuando el turno hizo alguna. La línea no lleva número de
turno: el número que imprimen `mj prompt` y `mj message` es el identificador que
acepta `mj wait --turn`, no un recuento. Con `--json`, el campo `stop_reason`
conserva la grafía propia del harness, como `EndTurn`, y `turn_id` y
`tool_calls` son campos separados.

`mj wait` responde a una de dos preguntas:

- `mj wait --session <id> --turn <turn-id>` espera hasta que ese turno haya
  terminado e indica cómo. El ID del turno es el número que imprimen `mj new` y
  `mj message`. Un reintento del turno por parte del servidor forma parte de él,
  pero nada que empiece trabajo nuevo lo hace: ni un turno que el agente inicia
  por su cuenta ni el trabajo en segundo plano que dejó en ejecución.
  Cuando la sesión sigue ocupada en el momento en que responde la espera, la primera línea termina con lo que está haciendo, con las palabras del tablero,
  por ejemplo
  `turn finished (completed, end of turn) in 5.3s; the session is not idle: [BG 2m10s]`.
  `--json` lo lleva como `next`.
- `mj wait --session <id>` sin `--turn` espera hasta que la sesión se asienta: el
  agente está inactivo, no hay nada en cola y la sesión puede aceptar un prompt.
  Eso incluye los turnos que el agente inicia por su cuenta, así que puede seguir
  esperando mucho después de que terminara el turno de tu prompt. Para saber
  cuándo terminó el turno de tu prompt, pasa `--turn` o usa `mj prompt`.

`mj resume` continúa una sesión que `mj suspend` suspendió. La sesión conserva
su id, su transcripción y su trabajo; Mjolnir aprovisiona un destino nuevo y
restaura el punto de control verificado. Todos los selectores son opcionales: el
propio registro de la sesión proporciona el perfil, el destino y el espacio de
trabajo, así que `mj resume --session
<id>` es el comando completo para continuar donde lo dejaste. `--profile` y
`--target` reanudan en otro lugar, y `--queue` decide si los prompts que estaban
en cola cuando se suspendió la sesión se inician o se descartan (`start` de forma
predeterminada).

`mj resume --history <history-id>` continúa una sesión encontrada en el índice
del historial, la ejecutara quien la ejecutara, de modo que un agente que buscó
trabajo anterior no tiene que decidir qué tipo de fila encontró. Mjolnir toma
una de tres vías e indica cuál tomó. Una sesión de Mjolnir de la que todavía
tiene un registro se reanuda exactamente como la reanuda `--session`. Una sesión
de Mjolnir cuyo registro destruyó la tarea de archivado se restaura: se inicia
una sesión nueva con un traspaso compactado a partir de la transcripción
indexada, usando `--profile` y `--target` cuando se indican y, si no, el perfil
y el destino registrados en el índice. La sesión de otra herramienta (Claude
Code, Codex, Kimi Code, Grok Build, Muse) se importa desde el propio directorio
personal de ese harness y luego se reanuda, lo que requiere que la sesión siga
ahí; el error indica la ruta indexada para que puedas importarla a mano si no lo
está. `--history` y `--session` son incompatibles entre sí, y `--json` responde
con `action` (`resume`, `restore` o `import`), `session_id` y `wiki_id`.

`mj sessions --session <id>` también acepta un ID del historial. Un id que no
corresponde a ninguna sesión de Mjolnir se busca en el índice y se notifica como
`mine`, `archived` o `native`, con la herramienta, la ruta indexada y el id de
sesión de Mjolnir cuando existe, para que un agente pueda explicar lo que
encontró antes de continuarlo.

El comando responde en cuanto el daemon ha tomado la sesión, porque restaurar un
archivo lleva minutos. Sigue con `mj wait --session <id>`, que se bloquea
mientras se ejecuta la reanudación e informa del motivo si falla, y luego con
`mj set-config`, `mj prompt` y `mj message` como para cualquier sesión activa. Una sesión que
ya está en ejecución se rechaza: suspéndela primero. `mj move` es el comando
para una sesión activa que deba continuar en otro lugar.

`mj sessions --json` y `mj sessions --session <id> --json` incluyen
`background_tasks`, con el `id` opaco de cada tarea, su `command`, su
`started_at_ms` y `can_stop`. Usa `mj stop-task --session <id> <task-id>` para
detener una tarea, o `--all` para solicitar la detención de todas las tareas
detenibles listadas en ese momento. Las tareas no compatibles se omiten y se
notifican. Con `--json`, el resultado contiene `session_id`,
`accepted_task_ids`, `skipped_task_ids` y un objeto `failures` que asocia los ID
de las tareas con sus errores. Se intentan todas las detenciones seleccionadas;
cualquier fallo hace que el comando salga con un estado distinto de cero. La
aceptación no garantiza que la tarea haya terminado: vuelve a examinar la sesión
para confirmar que desapareció.

`mj suspend` guarda una copia de recuperación verificada y libera el entorno. La
copia conserva solo el estado de Git: ramas, etiquetas, stashes, commits,
cambios preparados y sin preparar en archivos con seguimiento, y árboles de
trabajo vinculados. Los archivos sin seguimiento se pierden salvo que se les haga
`git add` antes. Los archivos ignorados por Git nunca se conservan.
`$MJ_KEEP_DIR` no se guarda. Una copia de trabajo sin aislamiento se queda en el
disco cuando se elimina su worker. Pasa `--dry-run` para inspeccionar los
archivos sin seguimiento, las operaciones de Git en curso y el tamaño estimado
de la instantánea sin suspender; pasa `--discard-untracked` o
`--abort-operation` para dar un consentimiento explícito a esas pérdidas en una
copia de trabajo gestionada; pasa `--without-checkpoint` (agregando `--yes`
cuando no existe ningún punto de control previo) para detener una sesión y
liberar su entorno sin guardar un punto de control nuevo. `mj suspend` informa
de la aceptación; sigue con `mj wait --session <id>` para observar la
finalización o un fallo notificado. Los subagentes de Mjolnir activos de una
sesión se detienen sin una copia de recuperación propia, y solo se suspende la
sesión. Cuando algunos de ellos no han devuelto sus informes, `mj suspend`
imprime una advertencia en la salida de error estándar, como
`warning: 2 sub-agents have not handed back; suspending stops them`. Con
`--json`, la respuesta lleva `stopped_subagents`, `subagents_not_handed_back` y
`warning` (que se omite cuando no hay ninguna). Cuando la sesión se reanuda, se
informa a su agente de qué subagentes se detuvieron. `mj interrupt-turn`
interrumpe solo el turno actual y mantiene la sesión disponible para otro
prompt. `mj restart
--session <id>` reinicia in situ el harness del agente de la sesión sin mover ni
reconstruir su copia de trabajo.

`mj purge-untracked` reescribe los puntos de control heredados (anteriores a
origin-delta) de las sesiones detenidas para reemplazar el contenido guardado de
los archivos sin seguimiento por archivos vacíos, manteniendo intactos el
historial de Git con seguimiento y el estado de la transcripción. Selecciona una
sesión con `--session <id>` o todas las sesiones detenidas con `--all`; pasa
`--dry-run` para estimar los bytes recuperados en el disco sin modificar los
archivos. Las sesiones que están en ejecución, que ya usan el formato
origin-delta o cuyo archivo está referenciado por un estado de recuperación
duradero se omiten y se notifican.

`mj review start` revisa el turno que una sesión acaba de terminar con el
revisor de la sesión, como hace `/review` en Prompt. Responde una vez abierta la
revisión, lo que puede tardar unos minutos mientras se elige e inicia un
revisor, y falla con el motivo cuando la sesión sigue trabajando, tiene prompts
en cola, es un subagente o no tiene ningún revisor utilizable.
`mj review status` imprime el estado de la revisión abierta, el rol del revisor
y el veredicto, o `no review is open`. `mj review show` imprime la salida por
revisor de una revisión terminada, incluidos el perfil, el modelo, el esfuerzo,
el informe de devolución completo, el veredicto y el uso de cada revisor. Sigue funcionando
después de que se destruyan las sesiones de los revisores, lo que ocurre cuando
termina su rol. Sin `--review`, muestra la revisión terminada más reciente; pasa
el id de revisión que indica un mensaje de veredicto para leer una anterior. El
prompt de la conversación sigue disponible mientras se ejecuta la revisión.
Consulta [Revisión de código](/es/turn-review/).

`mj destroy` elimina de forma permanente el registro de la sesión activa, el
entorno y el archivo de recuperación. Primero se indexa su conversación en el
índice del historial: `mj sessions --session <id>` puede encontrar la
conversación archivada, y `mj resume --history <id>` inicia una sesión nueva a
partir de ella. Eso restaura el contexto de la conversación, no la copia de
trabajo eliminada ni los archivos sin exportar.
Los clones gestionados nuevos no tienen ninguna rama en el repositorio de origen. `mj close` se eliminó: usa `mj suspend` para conservar la sesión, o `mj destroy` para
eliminarla (esto reemplaza a `mj close --force`). `mj cancel-turn` también se
eliminó; usa `mj interrupt-turn`. Ambos nombres antiguos fallan con un aviso que
indica su reemplazo y no realizan ninguna acción del ciclo de vida.

`mj export` escribe un parche o un bundle en `--out`, o en la salida estándar
cuando no se indica ningún archivo. Las exportaciones de parches incluyen todos
los cambios con seguimiento. Usa `mj fetch` para leer los archivos sin
seguimiento. `--kind branch`, en cambio, hace push del trabajo de la sesión e
informa de la rama y del remoto. Con `--json` y `--out`, `mj export` imprime un
objeto con la `path`, los `bytes` escritos y el `format` (`patch` o `bundle`);
con `--json` y sin `--out`, la propia exportación sigue siendo la salida.

`mj fetch` lee una ruta en el destino de una sesión, que puede ser otro host o
un contenedor, de modo que una sesión puede leer las pruebas que cita otra
sesión. Una `--path` relativa se resuelve en el directorio en el que se ejecuta
el agente de la sesión; una absoluta se lee tal como la escribe el destino.
Después de resolver los enlaces simbólicos, la ruta debe estar en el espacio de
trabajo de la sesión, en sus directorios de informes de subagentes o en el
directorio temporal del destino. Un archivo se copia tal cual. Un directorio
llega como archivo zip; los enlaces simbólicos que contiene se guardan como
enlaces, sin seguirlos. Fetch no impone ningún límite de tamaño. La
copia queda en `$TMPDIR/mjolnir/<session>/` seguida de la ruta en el destino,
con `.zip` después del nombre de un directorio, y `mj fetch` imprime esa ruta
local. Por ejemplo, `mj fetch --session d8443f17… --path /tmp/rust-veto-cf`
imprime `/tmp/mjolnir/d8443f17…/tmp/rust-veto-cf.zip`. Con `--json`, imprime la
`path` local, el `kind` (`file` o `directory`), la ruta `source` en el destino y
los `bytes` escritos. `--stdout`, en cambio, escribe el archivo, o el archivo
zip, en la salida estándar. El contenido de los archivos y de los archivos zip
pasa por archivos temporales y bloques de E/S en lugar de búferes de memoria con
el contenido completo. Si el daemon se reinicia durante una descarga, la CLI se
vuelve a conectar y la reintenta automáticamente; una descarga parcial nunca se
publica ni se escribe en stdout.

`mj fetch --ls` lista la ruta en la salida estándar en lugar de copiarla: las
entradas de un directorio por orden de nombre, o el propio archivo. Cada línea
indica el tamaño en bytes (`-` para un directorio), la hora de modificación en
UTC y el nombre, con `/` después de un directorio y `-> target` después de un
enlace simbólico. Los enlaces simbólicos se listan, no se siguen. Con `--json`,
imprime la `path` resuelta y un array `entries`; cada entrada tiene `name`,
`kind` (`file`, `directory`, `symlink` u `other`), `size`, `modified` (RFC 3339,
o null cuando el destino no registra ninguna) y `target` para un enlace
simbólico. `mj transcript`
pagina por `--after-seq`; usa el `next_after_seq` de la respuesta para la
página siguiente. Los roles seleccionados se filtran antes del límite de la
página. El cursor avanza sobre las entradas que quedan fuera de esa selección,
así que una página sin elementos coincidentes puede seguir avanzando.
`latest_seq` es la secuencia más reciente de la transcripción completa.
`--limit` establece un número objetivo de elementos coincidentes por página; las
entradas empatadas con la misma secuencia se mantienen juntas, así que una
página puede superar el objetivo.

Con `--finished-only`, `next_after_seq` es un cursor de reanudación exclusivo
para el prefijo terminado del agente: nunca pasa de la secuencia del mensaje del
agente abierto más antiguo en ese momento. Si la página llega a ese mensaje
abierto, el cursor se detiene en la secuencia anterior; vuelve a consultar con
ese mismo cursor, y el mensaje se devuelve después de que su cuerpo indique
`streaming: false`. Si antes se alcanza el límite de la página, el cursor es la
última secuencia devuelta. Cuando no queda ningún mensaje del agente abierto,
puede avanzar sobre las filas que no son del agente hasta `latest_seq`, incluso
cuando la página no tiene elementos. Aquí, «terminado» significa que el flujo
guardado estaba cerrado en el momento de la lectura. ACP todavía puede agregar
fragmentos tardíos al mismo `stable_id`; un consumidor que elimina duplicados
solo por `stable_id` puede ignorar esa revisión posterior.

Cada comando de esta sección, salvo `mj events` y `mj respond`, acepta `--json`
para imprimir su resultado JSON. Para `mj transcript`, el servidor aplica la
selección de roles predeterminada o la selección de `--role` repetida antes de
paginar, y devuelve `next_after_seq` y `latest_seq` con la respuesta.
`--finished-only` filtra los mensajes del agente y usa el cursor del prefijo
terminado descrito arriba.
`mj events` siempre imprime líneas JSON.
`mj login`, `mj go` y los comandos
`mj daemon` no aceptan `--json`. Los comandos de esta sección son clientes de la
[API HTTP](/es/api-reference/), que documenta las rutas, los resultados de la
espera, las condiciones previas de la exportación y el token bearer que leen
estos comandos. `mj api-info` imprime la URL base; `mj api-token` imprime el token bearer.

`mj new --workspace-id` selecciona un espacio de trabajo existente por su ID; `--workspace` lo selecciona por su nombre. `--project-directory` selecciona la ruta del proyecto, `--title`, `--model` y `--effort` establecen las opciones iniciales de la sesión, y `--prompt-file` lee el prompt inicial de un archivo. `--json` imprime el resultado como JSON. `--no-github-credentials` retiene las credenciales para la sesión y sus hijos. `--orchestrators` activa los orquestadores para los subagentes de Mjolnir en las sesiones nuevas o movidas.

`mj event` pone en cola un evento de buzón externo con una clave de idempotencia opcional; `--wake` inicia un turno si la sesión está inactiva. `clear-queue` cancela los prompts en cola, y `notices` lee los avisos de limpieza conservados, también después de destruir. `suspend --history-only` guarda el historial para una copia de trabajo nueva; `--fix-blockers` resuelve los bloqueos de Git que lo admiten. `--without-checkpoint` omite un punto de control nuevo, y `--yes` confirma cuando no existe ningún punto de control verificado. `--dry-run` inspecciona las pérdidas sin hacer cambios, y `--json` emite el resultado.

Consulta las [notificaciones](/es/notifications/), el [uso y la cuota](/es/usage-and-quota/) y [GitHub Watch](/es/github-watch/).

## Variables de entorno del operador

La mayor parte del comportamiento corresponde a la [configuración](/es/configuration/). Estas variables de entorno seleccionan ubicaciones del sistema de archivos o binarios auxiliares antes de que se cargue la configuración:

| Variable | Propósito |
| --- | --- |
| `MJ_CONFIG_DIR` | Directorio que contiene `config.toml`; reemplaza el directorio de configuración de la plataforma. |
| `MJ_DATA_DIR` | Raíz de la base de datos, los registros, los archivos y el resto del estado local de Mjolnir. |
| `MJ_WORKER_BINARY` | Binario de worker explícito compatible con el destino. |
| `MJ_WORKER_DIR` | Directorio en el que se buscan los binarios de worker incluidos. |
| `MJ_WORKER_URL` | URL alternativa de un worker remoto; puede contener `{target}` y requiere `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Digest hexadecimal de 64 caracteres obligatorio cuando se define `MJ_WORKER_URL`. |
| `MJ_VOICE_WORKER` | Ejecutable local explícito del worker de voz. |
| `CODEX_HOME` | Directorio personal de Codex que usan la detección de la configuración y la importación nativa. |
| `CLAUDE_CONFIG_DIR` | Directorio personal de Claude Code que usan la detección de la configuración y la importación nativa. |
| `KIMI_CODE_HOME` | Directorio personal de Kimi Code que usan la detección de la configuración y la importación nativa. |
| `GROK_HOME` | Directorio personal de Grok Build que usan la detección de la configuración y la importación nativa. |
| `DSH_ACP_DATA_DIR` | Directorio personal del perfil de DSH que usan la detección de la configuración y las sesiones; el estado nativo de DSH vive en su subdirectorio `dsh-home/`. |
| `DEEPSEEK_API_KEY` | Clave de API de DSH, que se pasa a las sesiones de DSH cuando las credenciales propias de DSH no contienen ninguna. Tiene prioridad sobre el `environment` del perfil. |
| `XDG_CONFIG_HOME`, `XDG_DATA_HOME` | Raíces de la configuración de Muse y del almacenamiento externo de sesiones nativas, respectivamente. |
| `GH_TOKEN` / `GITHUB_TOKEN` | Token de GitHub disponible para sincronizarse con todos los destinos activos, salvo un entorno de ejecución bare en esta máquina. |
| `SLOPCOP_TOKEN` / `SLOPCOP_SERVICE` | Inicio de sesión de slopcop sincronizado con todos los destinos activos, salvo un entorno de ejecución bare en esta máquina. Tienen prioridad sobre el inicio de sesión que guardó `slopcop login`, como ocurre en el propio slopcop. |
| `GIT_SSH_COMMAND` | Comando SSH para el Git que ejecuta el daemon para llegar a un remoto: la caché de clones (en este equipo o en la máquina SSH que la contiene), las comprobaciones de la base de los puntos de control, las comprobaciones de los árboles de trabajo gestionados y de la publicación en este equipo, y la lectura de su origen que hace un traslado. Si no está definida, se usa un comando no interactivo que confía en una clave de host nueva la primera vez que se usa. El Git que se ejecuta en un destino sigue la propia configuración de SSH de ese destino. |
| `RUST_LOG` | Filtro de registro del controlador. |

Definir `MJ_WORKER_URL` requiere `MJ_WORKER_SHA256`; no se acepta un worker descargado sin verificar. Un digest definido sin una URL se ignora.

Ejecuta `mj <command> --help` para ver la grafía exacta de la versión instalada y el resumen de opciones. Continúa con la [solución de problemas](/es/troubleshooting/) para los registros, el diagnóstico de los destinos y los fallos habituales de los comandos.
