---
title: "Máquinas SSH: entornos de ejecución bare y de contenedor"
description: "Configurar y verificar las máquinas SSH y los entornos de ejecución bare y de contenedor que se ejecutan en ellas."
sourceHash: "29627adfc015"
---

Una máquina SSH es un host remoto definido en `[machines.<id>]` con `kind = "ssh"`.
En ella pueden ejecutarse cuatro entornos de ejecución:

- `bare`: usa un directorio de proyecto Git existente en la máquina remota.
  **Crear una copia de trabajo aislada** elige un clon específico de la sesión en
  `.mj/clones/<session-id>` en lugar de usar directamente el directorio seleccionado.
- `podman`: inicia un contenedor sin root en una máquina Linux remota
  (el mismo modelo que en esta máquina, solo que se accede por SSH) y ejecuta la
  sesión dentro de él.
- `docker`: usa el daemon de Docker para Linux del host remoto; consulta
  [Docker para Mjolnir](/es/docker/).
- `apple-container`: ejecuta el entorno de ejecución de contenedores Linux de Apple en un Mac con
  Apple silicon; consulta [Apple container](/es/apple-container/).

Los cuatro recurren a la CLI `ssh` local en lugar de usar una biblioteca SSH.

## Compartir conexiones por host

Aprovisionar una sesión ejecuta entre 15 y 25 comandos `ssh` y `scp` contra el mismo
host, y cada sesión conectada mantiene abierto un proceso `ssh` más para su
relé. En unix, Mjolnir ejecuta estos comandos como sesiones sobre un pequeño número de conexiones compartidas
y ya autenticadas («masters»), en lugar de dejar que cada comando
pague su propio handshake.

Un `sshd` limita las sesiones de una conexión con `MaxSessions` (valor
de serie 10; algunos hosts lo suben a 64 o 200). Mjolnir no cuenta las sesiones ni
adivina ese número, porque lo decide el servidor, y otros procesos que comparten
los mismos sockets de control (un daemon superpuesto durante una actualización, `mj doctor`,
el autocompletado con Tab) usan sesiones que Mjolnir no puede ver. Solo registra qué
masters ha abierto para un host y si cada uno sigue vivo.

La asignación es un recorrido. Un comando empieza en el master que más recientemente inició
una sesión para ese host (un host empieza con el master 0), y cuando `sshd` rechaza
la sesión del comando, Mjolnir vuelve a ejecutar de inmediato el mismo comando en el siguiente
master que aún no ha probado para ese comando, volviendo al principio entre los masters que
existen. Solo cuando el comando ha probado todos los masters abre uno nuevo.
El comando rechazado nunca llegó a iniciarse, así que volver a ejecutarlo es seguro, y el recorrido
termina el reintento sin ninguna espera ni ningún intento gastado. El master inicial es solo
una pista: uno desactualizado cuesta algunos rechazos más y nunca un fallo. Otros
procesos encuentran los mismos masters por los nombres de sus sockets, así que los recorren de la misma
manera.

Un master que Mjolnir acaba de abrir debe aceptar una sesión antes de que nada
más lo use, así que Mjolnir ejecuta primero `true` en él, mientras mantiene los bloqueos de apertura.
Un servidor que rechaza incluso esa sesión no permite sesiones compartidas
en absoluto (`MaxSessions 0` en `sshd_config`). Mjolnir cierra entonces el master y
hace fallar el comando con un error que nombra el host y el ajuste, en lugar de
abrir masters uno tras otro o conectarse directamente. Para continuar, establece
`MaxSessions` en 1 o más en ese host, o establece `MJ_SSH_CONTROL_MASTER=off` para
dar a cada comando su propia conexión. El antiguo ajuste
`MJ_SSH_SESSIONS_PER_CONNECTION` se ignora.

### El marcador de inicio

Todo comando remoto que Mjolnir envía por `ssh`, en un master compartido o en su
propia conexión, empieza imprimiendo la línea `MJOLNIR-SSH-SESSION-STARTED` en
stdout (`printf '%s\n' '...'; <command>`, como línea de comandos para el shell de inicio de sesión
de la cuenta). Mjolnir elimina esa línea antes de que ningún llamador vea la salida, y
la trata como prueba de que el comando se inició. Una sesión cuyo stdout terminó
sin un solo byte nunca inició su comando, y solo entonces un rechazo (código de salida
255 con el stderr de un rechazo por `MaxSessions` o previo a la autenticación) es
un rechazo. Una sesión que imprimió algo, incluido el marcador, nunca se
reintenta, aunque después termine con 255 porque se cortó la conexión: puede que
ya haya cambiado algo. La única incertidumbre que queda es una conexión
que se corta después de que el shell remoto imprimiera el marcador pero antes de que el marcador
llegara a Mjolnir; ese comando se trata como si nunca se hubiera iniciado.

Un comando que transmite una entrada desde el llamador (una subida por la entrada estándar,
un punto de control, un relé en el nodo) no lee esa entrada, ni escribe nada de ella
en `ssh`, hasta que llega el marcador. Por tanto, una sesión rechazada no pierde nada
de ella, y Mjolnir vuelve a ejecutar el comando con la misma entrada. Esto necesita un host
cuyo shell de inicio de sesión pueda ejecutar la línea de comandos que Mjolnir ya envía; un host que
solo ejecuta un comando forzado y nunca ejecuta la línea retendría la entrada transmitida
hasta que `ssh` termine.

Los siguientes no llevan el marcador y mantienen la regla anterior (el rechazo se juzga
solo por el código de salida y el stderr): `scp`; `ssh -O check` y el abridor del master
(`-f -N`), que no ejecutan ningún comando remoto; el autocompletado remoto con Tab; y el envoltorio
de shell que `mj move` pasa a `rsync --rsh`, porque rsync lee el stdout de ese `ssh`
como su propio protocolo. `mj move` vuelve a ejecutar todo el rsync cuando los
mensajes de `ssh` que rsync retransmite por stderr muestran un rechazo: una transferencia es
idempotente y se reanuda a partir de sus archivos parciales, y el siguiente intento pasa al
siguiente master (o espera, si el rechazo es previo a la autenticación) como cualquier otro
comando.

Mjolnir abre cada master explícitamente con `ssh -f -N -o ControlMaster=yes
-o BatchMode=yes -o ControlPersist=60` y lo confirma con `ssh -O check`.
Todos los demás comandos se ejecutan entonces con `ControlMaster=no`, el
`ControlPath` del master y `ProxyCommand=false`. Esa combinación solo puede usar el
master: si el master ha desaparecido, el comando falla de inmediato con el código de salida 255
en lugar de abrir en silencio su propia conexión. Mjolnir vuelve entonces a comprobar el master,
lo vuelve a abrir y reintenta el comando. Si no se puede abrir un master
en absoluto, el comando falla con un error que nombra el host y cita el propio
mensaje de `ssh`. Un master termina 60 segundos después de que se cierre su última sesión, así que
los procesos `ssh` pueden sobrevivir al daemon durante ese tiempo.

Los sockets de control están en `$XDG_RUNTIME_DIR/mjolnir/<instance>/` cuando esa
variable está definida, y en `<data dir>/ssh/` en caso contrario. `<instance>` es
`default` para la instancia predeterminada, el nombre para `--instance`, y un
hash de 16 caracteres del directorio de datos cuando solo está definido `MJ_DATA_DIR`.
Cada instancia tiene su propio directorio, así que dos daemons nunca comparten un master. Un socket se llama `<hash>-<shard>`, donde el
hash cubre la dirección y tus `extra_args`, y el número de shard cuenta
los masters de ese host a partir de 0. Un archivo `<hash>-<shard>.lock` junto a cada
socket hace que los procesos de la misma instancia (por ejemplo, el daemon antiguo y el nuevo
durante un reinicio) se turnen para comprobar y abrir ese master, de modo que
nunca abren dos. La ruta del socket es el valor de una opción de `ssh`, que
`ssh` divide por los espacios en blanco, así que una ruta que contiene un espacio o `%` se entrecomilla y
se escapa para el propio analizador de `ssh`: macOS guarda sus datos en
`~/Library/Application Support/mjolnir`, y, de lo contrario, ese espacio terminaría
la opción antes de tiempo y haría que `ssh` rechazara toda la línea de comandos. Mjolnir crea
el directorio con el modo
`0700`. Si no puede, o si la ruta del socket fuera demasiado larga para una dirección de socket
unix, cada comando abre en su lugar su propia conexión. Los comandos que comparten
un master también comparten su suerte: si se corta la conexión subyacente, todas las
sesiones que hay en ella fallan a la vez.

Dos tipos de comandos solo *reutilizan* un master y nunca crean uno: las
comprobaciones de validación de destinos (incluida la comprobación de conectividad de `mj doctor`) y el
autocompletado remoto con Tab. Establecen un `ConnectTimeout` corto y un keepalive de un solo
fallo para fallar rápido en lugar de bloquear la interfaz, y un master
con esa configuración cortaría todas las sesiones posteriores tras un bloqueo de
un par de segundos. Llevan `ControlMaster=no` y la ruta de un master,
así que se unen a él cuando está activo y, si no, abren su propia conexión
directa. Una comprobación hace el recorrido como cualquier otro comando: `mj doctor` y el autocompletado con Tab
empiezan en el master 0 en su propio proceso, y cuando el servidor rechaza la comprobación
porque el master está lleno, el siguiente intento prueba el socket del siguiente master,
uniéndose a él si algún proceso lo abrió y conectándose directamente en caso contrario. Una comprobación
nunca abre un master.

Todo rechazo ocurre antes de que se inicie el comando remoto, así que Mjolnir vuelve a ejecutar el
comando. Las reglas dependen de lo que diga el rechazo:

- Una sesión que `sshd` rechaza en un master (`MaxSessions`) pasa de inmediato al siguiente
  master, sin espera y sin gastar ningún intento. Solo se registra en el nivel
  debug. Si un comando no tiene ningún master compartido que recorrer (tus propios
  `extra_args` configuran el uso compartido), lo intenta hasta tres veces con un retraso
  creciente y luego registra una advertencia que dice «refused another session on a shared
  connection (MaxSessions)».
- Una conexión cerrada antes de la autenticación (`MaxStartups`) significa que `sshd` está activo
  y pide al cliente que vuelva más tarde. Mjolnir espera y lo intenta de nuevo en
  el mismo master (que comprueba primero, porque el master puede haber muerto),
  con un retraso creciente y aleatorio de hasta unos segundos, hasta que el comando
  entra o la operación se cancela o alcanza su propio plazo. Cada
  reintento se registra como advertencia, y cuando un comando lleva rechazado más de un
  minuto, Mjolnir registra una advertencia más que lo indica. Algunas vías internas no se pueden
  cancelar (por ejemplo, parte de la limpieza tras destruir una sesión); esas
  se detienen tras tres intentos.

Las lecturas de Git del propio tablero para el encabezado de la conversación, la comprobación de capacidad
y la conexión de relé con el worker de cada sesión se reintentan de la misma manera, y lo mismo
hacen los comandos que transmiten una entrada desde el llamador. Un comando que el daemon ejecuta en
su nodo se reintenta en el nodo, donde vive la conexión: el nodo reserva
la sesión, retiene la entrada del daemon hasta que se inicia el comando y su
stderr hasta que el comando se ha iniciado o se ha clasificado su salida, y
descarta el stderr de un intento rechazado, de modo que el daemon ve una sola ejecución. Preparar una
sesión así en el nodo (abrir su master) reintenta un rechazo previo a la autenticación
hasta que tiene éxito o el daemon cancela el flujo.

Si los `extra_args` del destino ya establecen `ControlMaster`, `ControlPath` o
`-S`, Mjolnir no agrega ninguna opción de uso compartido para ese destino y te deja
el uso compartido a ti. Un host de salto `-J` en `extra_args` se usa cuando se abre un
master. Para desactivar por completo el uso compartido, establece `MJ_SSH_CONTROL_MASTER=0` (`off`,
`false` y `no` también funcionan) en el entorno del daemon; cada comando
abre entonces su propia conexión. El uso compartido es solo para unix; OpenSSH para Windows no
lo implementa.

## Concurrencia de conexiones

Mjolnir no impone en el cliente ningún límite a los comandos o las conexiones SSH
concurrentes. En Unix, los comandos normalmente usan canales sobre una conexión OpenSSH
compartida; solo abrir una conexión se autentica y cuenta para el
`MaxStartups` del `sshd` remoto. Cuando un servidor rechaza una conexión antes de la
autenticación, Mjolnir reconoce el rechazo y reintenta la invocación hasta que
entra o la operación se cancela, porque el comando remoto nunca llegó a ejecutarse. Los comandos en plataformas sin uso compartido
de conexiones abren su propia conexión y usan el mismo reintento ante rechazos.

## Requisitos previos que configuras a mano

- **SSH con claves que funcione de forma no interactiva.** Mjolnir ejecuta `ssh` sin
  pseudoterminal y no pide ninguna contraseña ni frase de contraseña, así que el
  usuario de destino ya debe aceptar tu clave sin interacción (una clave
  desbloqueada, `ssh-agent` o una clave sin frase de contraseña).

  El que ejecuta `ssh` es el daemon, no el cliente, así que necesita llegar al agente. Un
  cliente local envía su `SSH_AUTH_SOCK` actual con cada solicitud a la API, y
  el daemon lo usa mientras sea un socket activo que pertenece a este usuario; por tanto, un agente que
  se inicia después del daemon se detecta sin reiniciar. Un daemon
  que se inicia antes de que exista ningún agente (al iniciar sesión, por ejemplo) sigue necesitando una
  ruta que no cambie: da al agente un socket estable, como el
  `ssh-agent.socket` de systemd (`$XDG_RUNTIME_DIR/ssh-agent.socket`), o reinicia
  el daemon una vez desde un shell que tenga el agente. Un daemon en otro host
  (un daemon colocado por SSH o un daemon en contenedor) usa el agente de su propio host, no
  el del cliente.
- **Una política de claves de host que hayas elegido.** De forma predeterminada, Mjolnir pasa
  `-o StrictHostKeyChecking=accept-new`: `ssh` confía en una clave de host que nunca ha
  visto y la registra en `known_hosts`, y rechaza una clave que ha cambiado.
  Por lo demás, Mjolnir no gestiona `known_hosts`. Para exigir que la clave
  ya esté en `known_hosts`, agrega la opción a los `extra_args` de la máquina:

  ```toml
  [machines.builder]
  kind = "ssh"
  host = "builder"
  extra_args = ["-o", "StrictHostKeyChecking=yes"]
  ```

  OpenSSH usa el primer valor que ve para una opción, y Mjolnir coloca
  `extra_args` antes de sus propios valores predeterminados, así que este ajuste gana. Lo mismo vale
  para `UserKnownHostsFile` y cualquier otra opción. Establecer
  `StrictHostKeyChecking yes` en `~/.ssh/config` no basta: las opciones de
  la línea de comandos tienen prioridad sobre el archivo de configuración. Agrega primero la clave del host, por
  ejemplo con `ssh-keyscan <host> >> ~/.ssh/known_hosts` después de haber
  comprobado la huella de la clave.
- Para un entorno de ejecución bare: **un proyecto Git remoto existente con un `HEAD` válido.** El
  usuario SSH debe poder crear `.mj/clones/` dentro del
  repositorio cuando se selecciona **Crear una copia de trabajo aislada**. Los cambios sin commit
  del origen no se copian en ese clon.
- Para un entorno de ejecución Podman: **Podman sin root en el host Linux remoto**, que cumpla las mismas
  condiciones que Mjolnir espera en local. Consulta [Podman para Mjolnir](/es/podman/): el
  host remoto necesita Podman 4.0 o posterior y la misma configuración de espacios de nombres de usuario
  sin root que un host Podman local.
- Para un entorno de ejecución Apple container: **el paquete `container` firmado de Apple, macOS 26
  o posterior y Apple silicon**. Sigue las [instrucciones de instalación
  oficiales](https://github.com/apple/container#initial-install) en el Mac.
  Mjolnir inicia el servicio e instala el kernel predeterminado si hace falta al lanzar.
  Mjolnir ejecuta `container` con el `PATH` del sistema del Mac tomado de `/etc/paths`,
  que incluye `/usr/local/bin`, donde lo instala el paquete, así que la cuenta
  SSH no necesita ninguna configuración del shell. Mjolnir comprueba estos mismos comandos
  antes de ofrecer o lanzar el entorno de ejecución.

## Configuración de máquinas y entornos de ejecución

El host SSH es una entrada `[machines.<id>]`, y cada entorno de ejecución que hay en él nombra esa
máquina. Las sesiones se ejecutan en entornos de ejecución, así que una máquina sin entorno de ejecución no se ofrece
como destino de sesión.

No tienes que escribir tú mismo los entornos de ejecución. Cada vez que `mj` se inicia y cada
vez que abres el selector de nueva sesión o de reanudación, Mjolnir pregunta a cada máquina qué
puede ejecutar, con una llamada SSH por máquina que ejecuta todas las comprobaciones y
se desconecta, y agrega cada entorno de ejecución que puede ejecutar por primera vez: un entorno de ejecución `bare` con el nombre de
la máquina cuando el host es Linux o macOS en x86_64 o arm64,
`<machine>-podman` y `<machine>-docker` para cada motor que supera la misma
comprobación que ejecuta un inicio, y `<machine>-apple-container` cuando la máquina es
macOS 26 o posterior con Apple silicon y una instalación de Apple container que funciona. Esto
incluye las máquinas que ya tienen entornos de ejecución, así que Docker instalado más tarde en un
host que ya usas aparece sin ninguna configuración. Configuración › Entornos de ejecución › Detectar entornos de ejecución lo comprueba a petición. Un entorno de ejecución
cuya máquina no respondió, o cuyo motor dejó de funcionar, se deja fuera de
los selectores y se nombra bajo la lista con el motivo. Una máquina que responde
sin nada utilizable, o que no responde, no conserva ningún entorno de ejecución; Configuración ›
Máquinas, el selector de nueva sesión y `mj doctor` explican el motivo, con la solución. Para no usar
un entorno de ejecución que no quieres, establece `enabled = false` en él (o desmarca Activado en
Configuración › Entornos de ejecución): la detección nunca agrega un tipo que la máquina ya tiene
configurado. Para dejar de usar un host por completo, elimina la máquina.

Las claves de la máquina son:

| Clave | Obligatoria | Notas |
| --- | --- | --- |
| `kind` | sí | `ssh`. |
| `host` | sí | Dirección SSH: nombre de host, IP o un alias de tu configuración de SSH. |
| `user` | no | Usuario de inicio de sesión SSH; omítelo para usar tu configuración de SSH o el predeterminado. |
| `identity_file` | no | Ruta de la clave privada. |
| `extra_args` | no | Argumentos adicionales para cada invocación de `ssh` de esta máquina. Van antes de las opciones propias de Mjolnir, así que tienen prioridad sobre los valores predeterminados de Mjolnir. |
| `workspace_prefix` | no | Ruta del ciclo de vida de cada sesión que se registra para la limpieza como `<prefix>/<session-id>`. No selecciona ni reubica el proyecto Git. De forma predeterminada es `.local/share/hel/workspaces`, relativa al directorio personal de inicio de sesión. |

Un entorno de ejecución `bare` en la máquina también admite:

| Clave | Obligatoria | Notas |
| --- | --- | --- |
| `permissions` | no | `guardian` (el predeterminado) conserva las aprobaciones configuradas del harness; `yolo` se ejecuta sin restricciones. |

Las aprobaciones del guardián son compatibles con Codex, Claude Code, Grok Build, OpenCode
y Muse Code. Kimi no las ofrece.

```toml
[machines.builder]
kind = "ssh"
host = "builder"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

### Hosts macOS, incluidos los Mac de EC2

Usa Docker o Apple container para las sesiones en contenedor en estos hosts. Los entornos de ejecución
Podman requieren un host Linux.

Un entorno de ejecución SSH bare puede ejecutarse directamente en un Mac Intel o con Apple silicon. El
controlador detecta el sistema operativo y la arquitectura remotos y sube
el worker de su propia versión. Los controladores Linux pueden gestionar workers de Mac;
los archivos de las versiones incluyen los dos workers de macOS por arquitectura, y cada paquete npm de macOS
incluye el worker de su propia arquitectura.

Activa Sesión remota en el Mac y configura el acceso SSH con claves no interactivo.
Instala un Git que funcione (incluidas las Command Line Tools de Xcode si usas el Git de Apple),
curl y las herramientas que necesite tu proyecto. Los harness basados en Node reutilizan
Node.js 22 o posterior con npm y npx cuando el entorno de inicio de sesión los proporciona;
la alternativa npm de DSH necesita Node.js 24.9 o posterior. Si no, el worker descarga
y verifica su Node.js fijado con curl. Mjolnir comprueba el entorno de ejecución a través
del shell de inicio de sesión de la cuenta, así que la configuración del PATH de Homebrew debe ir en la
configuración de inicio de sesión de ese shell, como `.zprofile` para zsh. El worker usa el
entorno de inicio de sesión de la cuenta de destino y luego aplica cualquier sustitución del entorno
del perfil que esté configurada. Los comandos de Apple container se ejecutan por SSH no interactivo con el
`PATH` del sistema del Mac tomado de `/etc/paths`,
así que `/usr/local/bin/container` del paquete oficial se encuentra sin ninguna
configuración del shell.

```toml
[machines.mac]
kind = "ssh"
host = "my-mac"

[targets.mac]
kind = "bare"
machine = "mac"
permissions = "guardian"
```

Selecciona un proyecto Git existente en el Mac al iniciar una sesión. Los espacios de trabajo
y los puntos de control siguen el mismo ciclo de vida SSH bare que se describe más abajo. Cerrar
una sesión no apaga el Mac ni detiene otras sesiones.

Para los Mac de EC2, aprovisiona tú mismo la instancia y el Dedicated Host, y luego usa su
dirección SSH en esta configuración. El host persiste después de que se cierren las sesiones.
Esta configuración SSH no asigna ni libera hosts de AWS, no instala Xcode
ni gestiona identidades de firma. Para los hosts Podman Linux en EC2, usa `mj ec2 create`.

Si desarrollas a partir del código fuente, proporciona un worker compilado a partir de la misma revisión
del código que el controlador. `MJ_WORKER_DIR` acepta
`mj-worker-aarch64-apple-darwin` o `mj-worker-x86_64-apple-darwin`; el antiguo
`mj-worker-universal-apple-darwin` combinado se sigue aceptando como alternativa para los
bundles anteriores a la separación por arquitectura. Compila un worker específico de una arquitectura
en cualquier host, en la misma copia del código que el controlador, con
`GOOS=darwin GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=<dir> go/scripts/build.sh`
(`GOARCH=amd64` para un Mac Intel); copia `<dir>/mj-worker` con el nombre
correspondiente en ese directorio. No se pueden mezclar un controlador de una versión publicada y un worker de otra
revisión.

### Cómo se prepara un proyecto bare remoto

El asistente de nueva sesión pide un directorio Git absoluto existente en el host
SSH. Mjolnir valida esa ruta de forma remota; no clona en ella ningún bundle
configurado.

**Crear una copia de trabajo aislada** está activado de forma predeterminada para una copia de trabajo principal y desactivado para
un árbol de trabajo vinculado existente; puedes cambiar cualquiera de las dos opciones en la revisión final.
Cuando está marcado, Mjolnir crea un clon independiente en
`<repository>/.mj/clones/<session-id>` sobre la rama predeterminada. Los cambios de la
copia de trabajo de origen se quedan allí. Cuando está desmarcado, la sesión usa directamente la
copia de trabajo seleccionada.

Como la sesión trabaja en una copia de trabajo que pertenece al host, se queda
allí: `mj move` y `mj resume` rechazan un destino en otra máquina
(`this session's working tree lives on <host>; resume it there`). Cambiar
el perfil sin cambiar de host funciona. Para continuar en otro sitio, haz push de la rama de la sesión
e inicia una nueva sesión a partir de ella.

`workspace_prefix` es independiente de este flujo de trabajo del proyecto. Deriva una
ruta del ciclo de vida que pertenece a Mjolnir, que se registra con el destino y se elimina
durante el desmontaje. No controla el proyecto seleccionado, la ubicación del árbol de trabajo
vinculado ni las raíces fijas del worker y de los perfiles preparados. Un `~/` inicial se
trata como relativo al directorio personal de inicio de sesión SSH; deja el valor predeterminado salvo que necesites un
espacio de nombres de limpieza distinto.

Un entorno de ejecución Podman siempre se ejecuta sin restricciones y no acepta `permissions`.
Admite las mismas claves de contenedor que un entorno de ejecución Podman local (`image` y, opcionalmente,
`platform`, `cpus`, `memory`, `environment`, `pull_policy`,
`workspace_storage`):

```toml
[targets.builder-podman]
kind = "podman"
machine = "builder"
```

## Verificar un destino

`mj doctor` incluye una comprobación dedicada para cada entorno de ejecución de una máquina SSH, y una
comprobación `machine.<id>` para una máquina que no tiene entorno de ejecución, que indica lo que encontró
el sondeo. Primero
comprueba la conectividad con `ssh -o BatchMode=yes <host> true`, y sus
mensajes de error incluyen el comando exacto para corregir las causas habituales
(`ssh-copy-id` para la autenticación con clave, `ssh-keyscan` para una clave de host no confiable). Para
un entorno de ejecución Podman, ejecuta luego las mismas comprobaciones de Podman que en esta máquina, por
SSH. Con `--smoke`, Podman por SSH también recibe una prueba desechable de run/exec/remove;
un entorno de ejecución bare no tiene prueba de humo.

También puedes comprobar siempre a mano la accesibilidad
antes de confiar en un destino:

```console
ssh <host> true
```

Si eso funciona de forma no interactiva, las propias invocaciones SSH de Mjolnir también deberían funcionar.
