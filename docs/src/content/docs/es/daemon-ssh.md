---
title: Ejecutar el daemon por SSH
description: Usar un tablero nativo de Windows o un navegador con un daemon de Mjolnir en un equipo Linux.
sourceHash: "728236586e95"
---

La ubicación SSH te permite ejecutar el daemon de Mjolnir en otro equipo Linux
y usar el tablero en el terminal en tu equipo de escritorio, incluido el
`mj.exe` nativo en Windows. El equipo Linux es dueño de tus sesiones, workers,
configuración y credenciales de los harness. Tu equipo de escritorio se conecta
a su conexión de control a través de SSH. El navegador se conecta directamente
al visor web del equipo Linux.

## Conectar tu equipo de escritorio

Instala Mjolnir en ambos equipos siguiendo sus propias [instrucciones de instalación](/es/install/).
El cliente y el daemon deben usar el mismo protocolo; compilaciones distintas
pueden conectarse cuando sus protocolos coinciden.

La primera vez que ejecutas `mj` en un equipo que nunca ha ejecutado un daemon,
pregunta dónde debe ejecutarse el daemon. Elige la segunda respuesta e
introduce una dirección SSH (`user@host`, o un Host de tu configuración de SSH).
Mjolnir se conecta a ella, inicia su daemon si hace falta y guarda la tabla
`[daemon]` de más abajo solo después de que esa conexión funcione. Si no puede
conectarse, muestra el error de SSH y vuelve a preguntar; puedes volver atrás e
iniciar un daemon en este equipo en su lugar. SSH ya debe funcionar sin pedir
contraseña. Pulsa Ctrl-C para cancelar un intento de conexión. Ante una pregunta, Ctrl-C o Ctrl-D sale sin elegir. Para pasar opciones como
`-i` o un puerto, defínelas en tu configuración de SSH o en `ssh_args` más abajo.

Para establecer tú mismo la ubicación, o para cambiarla más adelante, define esto
en la configuración de Mjolnir de tu equipo de escritorio:

```toml
[daemon]
runtime = "ssh"
host = "linux-box"             # an SSH destination or ~/.ssh/config alias
instance = "remote-dev"        # optional; defaults to the client's instance (none: the remote's own)
ssh_args = []                  # for example ["-i", "C:/Users/me/.ssh/id_ed25519"]
remote_command = "mj"           # or the installed executable's absolute Linux path
```

Solo esta tabla de ubicación va en el equipo de escritorio. Todas las demás
opciones viven en la máquina del daemon; usa el tablero para editar la
configuración del daemon. Para mantener una configuración separada para el
desarrollo, selecciona la misma instancia con nombre en cada invocación:

```console
mj --instance remote-dev daemon status
mj --instance remote-dev
```

El estado indica el host del daemon configurado y la instancia remota, el
archivo de configuración del cliente, ambas compilaciones y ambas versiones del
protocolo. Informa de `same_source: true` cuando las compilaciones coinciden. Si
los protocolos difieren, actualiza el lado más antiguo a través de su propio
canal de instalación. El cliente SSH nunca instala ni reemplaza el daemon
remoto.

SSH debe funcionar con autenticación por clave y una clave de host de confianza
antes de que Mjolnir se conecte. Conéctate primero con `ssh linux-box` para
verificar el acceso y la confianza en el host. Usa tu configuración de SSH o
`ssh_args` para las opciones de conexión. Mjolnir ejecuta `remote_command` a
través del shell de inicio de sesión del usuario remoto, por lo que el perfil
del shell debe poner el `mj` instalado en el PATH. Si no lo hace, usa una ruta
absoluta como `/home/me/.local/bin/mj`. La configuración remota debe usar la
ubicación en el host o en contenedor, en lugar de reenviar a otro daemon por
SSH.

## Proyectos y configuración

Las rutas de proyecto se refieren a la máquina del daemon. Indica una ruta de
Linux explícita al iniciar una sesión desde la línea de comandos:

```console
mj --instance remote-dev go --path /home/me/Projects/my-project
```

Tu directorio actual de Windows no es una ruta de proyecto de Linux. El tablero
en el terminal y el navegador son las interfaces de cliente remotas. El tablero
usa SSH para el control del daemon. Los comandos de la CLI `mj` que usan la API
HTTP se conectan directamente al visor, por lo que el visor debe ser accesible
desde el equipo cliente.

## Acceder al visor web

SSH transporta la conexión de control, no el tráfico HTTP del visor web. Abre
en tu navegador la URL del visor que anuncia el daemon. El equipo de escritorio
debe poder acceder directamente a esa dirección.

En el equipo Linux, usa una detección de Tailscale que funcione:

```toml
[phone]
tailscale_detect = true
```

O configura una dirección accesible y TLS, con los archivos de certificado en
Linux:

```toml
[phone]
bind = "192.168.1.50:8080"
tls_cert = "/home/me/certs/viewer.crt"
tls_key = "/home/me/certs/viewer.key"
```

Consulta [Visor web](/es/web-viewer/) para la configuración. Una dirección de
loopback anunciada, como `127.0.0.1`, o un comodín, como `0.0.0.0`, produce un
error que te indica que configures la dirección del visor del daemon. Las
conexiones de control pueden funcionar mientras el visor sigue inaccesible. Un
daemon en un contenedor remoto no publica su visor en este modo.

## Inicios de sesión, importación, voz e imágenes

**Configuración → Inicio de sesión** inicia el inicio de sesión del harness en
la máquina del daemon y muestra su terminal en un panel del tablero. Pulsa
**Ctrl+]** para cerrar el panel. Es posible que las devoluciones de llamada OAuth
del navegador a `localhost` en el equipo Linux no se completen desde tu equipo de
escritorio. Los métodos de pegar un código y de clave de API evitan esa
devolución de llamada; los métodos disponibles dependen del harness. Cuando la
máquina del daemon no tiene escritorio, el inicio de sesión de ChatGPT de Codex
usa un código de dispositivo: el panel muestra una dirección web y un código, y
terminas de iniciar sesión desde un navegador en cualquier equipo.

**Importar** lee el historial de tu harness en el equipo cliente y lo sube al
daemon. Elige la ruta del proyecto en la máquina del daemon en el cuadro de
diálogo de importación, o pasa `--path` a `mj import`. Puedes cancelar mientras
se sube el historial. Una vez que el daemon empieza a registrar la importación,
ya no es posible cancelar. El visor web no ofrece la importación.

**Voz** graba el audio en el cliente y lo envía al daemon para su transcripción
con las credenciales del daemon. **Pegado de imágenes** sube la imagen al daemon
cuando la pegas en un mensaje.

El trabajo del tablero que lee el estado de la máquina también se ejecuta en el
daemon. Esto incluye el autocompletado de rutas, la detección de proyectos y de
configuración, las pruebas de destinos y la instalación de la caché de
compilación `mbx`. El tablero no necesita esas rutas ni esas herramientas en el
equipo cliente.

## Compilaciones de desarrollo

Para probar un cliente de Windows compilado desde el código fuente contra un
daemon compilado desde el mismo commit, compila ambos en la copia de trabajo del
equipo Linux. `mj` es Go puro, así que Linux también compila el cliente de
Windows, y Windows no necesita herramientas de compilación:

```bash
scripts/install.sh
GOOS=windows GOARCH=amd64 MJ_GO_OPTIMIZE=1 MJ_GO_PACKAGES=./cmd/mj \
  MJ_GO_OUTPUT="$PWD/go/bin/windows" go/scripts/build.sh
```

El primer comando instala la compilación de Linux (consulta `CONTRIBUTING.md`).
El segundo escribe `go/bin/windows/mj.exe`. Copia ese archivo al equipo Windows,
sobre el `mj.exe` de una instalación existente
(`%LOCALAPPDATA%\Programs\Mjolnir\bin` de forma predeterminada) o en cualquier
directorio del PATH, configura la ubicación SSH de la instancia seleccionada y
ejecuta `mj --instance remote-dev daemon status`: indica el host configurado y
ambas compilaciones, e informa de `same_source: true` cuando coinciden.
