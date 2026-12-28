---
title: Destinos
description: Comparar los destinos de ejecución locales, de contenedor, SSH y AWS, y elegir el modelo adecuado de aislamiento, proyecto, recursos y ciclo de vida.
sourceHash: "d8785739075f"
---

Un entorno de ejecución es una plantilla de ejecución con nombre en
`[targets.<id>]`, y nombra la máquina en la que se ejecuta, definida en
`[machines.<id>]`. Una sesión combina un [perfil](/es/profiles/), un destino y
un [bundle](/es/workspaces-bundles/#los-bundles-definen-proyectos-gestionados) configurado
o un directorio de proyecto existente. El destino decide dónde se ejecuta el
trabajo, qué aislamiento contiene las acciones sin restricciones del agente,
cómo se crea el espacio de trabajo y qué se elimina tras una detención
verificada.

Las opciones de destino locales se proporcionan automáticamente y no se
requiere ningún comando de configuración. Las sesiones se ejecutan en este
equipo hasta que le das a Mjolnir otro sitio donde ejecutarlas.

## Ejecutar en otra máquina

Elige **Agregar una máquina** e introduce la dirección SSH de la máquina, como
la escribirías después de `ssh`: `user@host`, `host:port`, una dirección
`ssh://user@host:port` o un `Host` de tu configuración SSH. **Agregar una
máquina** está en cada lugar que muestra dónde puede ejecutarse una sesión:

- en el panel Destinos del tablero, a la derecha de su fila de encabezado, y en
  el menú bajo su título (**Agregar una máquina…**);
- en el paso de destino de los asistentes de nueva sesión, Reanudar y Mover
  (**Agregar una máquina…**) y, cuando un asistente se salta ese paso porque
  solo hay un entorno de ejecución, en el paso en el que aterriza, junto a una
  línea que indica dónde se ejecuta la sesión;
- en la paleta de comandos (**Agregar una máquina**);
- en la interfaz web y la aplicación de escritorio, en la página Destinos y bajo
  la lista de destinos de Nueva sesión;
- en la aplicación de escritorio, bajo **Dónde se ejecutan las sesiones** al
  final de la barra lateral y en la ventana vacía.

La dirección es todo lo que Mjolnir necesita. Pone a la máquina el nombre del
host (`builder` para `ubuntu@builder.example.com`) y rellena el host, el
usuario y, cuando lo indicas, el puerto. La conexión es OpenSSH sin más, así que
las claves y los hosts de salto vienen de tu configuración SSH; la página de la
máquina en **Configuración → Máquinas** también tiene un archivo de clave y
argumentos SSH adicionales.

Mjolnir pregunta a la máquina qué puede ejecutar en cuanto introduces la
dirección, con una sola llamada SSH, y la página de la máquina muestra la
respuesta bajo su configuración. Una máquina que responde obtiene un entorno de
ejecución por cada cosa que se encuentra allí: un worker bare, y Podman, Docker
o Apple container donde haya uno instalado. Una máquina que no responde aparece
con el motivo y la solución, por ejemplo instalar tu clave pública con
`ssh-copy-id`; **Probar** en su página vuelve a preguntar cuando lo hayas
corregido.

Guarda, y los nuevos entornos de ejecución aparecen en el panel Destinos y en
los asistentes. Un asistente que dejaste para agregar la máquina se vuelve a
abrir en su paso de destino; en la interfaz web y la aplicación de escritorio,
**Volver a Nueva sesión** o **Volver a Destinos** te devuelve allí una vez
guardada la máquina. Cada vez que la configuración gana una máquina, desde
cualquiera de estos lugares o al editar `config.toml`, el daemon le pregunta en
segundo plano qué ejecuta, y un aviso indica qué ejecuta o por qué no ejecuta
nada.

## Usar otro entorno de ejecución en este equipo

Instala Podman o Docker (o Apple container en macOS 26 con Apple silicon).
Mjolnir encuentra el motor en su siguiente comprobación y lista un entorno de
ejecución para él; no hay nada que configurar. Hasta entonces, el asistente de
nueva sesión y la página Destinos indican que no se encontró ningún motor de
contenedores aquí y que basta con instalar uno. **Detectar entornos de
ejecución** pregunta a la vez a este equipo y a cada máquina, agrega lo que cada
uno ejecuta ahora e indica por qué dejó algo fuera. Está en **Configuración →
Entornos de ejecución** en el terminal y en la interfaz web, y en la interfaz
web y la aplicación de escritorio también en la página Destinos y bajo la lista
de destinos de Nueva sesión. **prefix+s
Configuración → Entornos de ejecución** cambia la imagen, el tamaño y los
permisos de un entorno de ejecución, y lo desactiva.

## Qué comprueba Mjolnir

Mjolnir comprueba lo que hay cuando arranca el tablero, cada vez que abres el
selector de nueva sesión o de reanudación, y cuando la configuración gana una
máquina, en segundo plano. Mira este equipo directamente y cada máquina
SSH con una sola llamada SSH, y agrega lo que es
nuevo: un entorno de ejecución por cada motor que una máquina ejecuta por
primera vez (Podman, Docker, Apple container o un worker bare), en todas las
máquinas. Los selectores solo listan lo que encontró allí la última
comprobación. Nada se muestra como «comprobando»: hasta que llega una
respuesta, el selector muestra la última, y la lista solo cambia cuando llega
una respuesta. Un entorno de ejecución que ha desaparecido, como un Docker que
se detuvo o un host que no respondió, se omite y se nombra bajo la lista con el
motivo y la solución; un entorno de ejecución local estándar cuyo motor nunca se
instaló se omite sin una línea propia, y cuando no hay ninguno instalado, una
línea lo indica. Una máquina que sigue sin entorno de ejecución explica por qué
en Configuración, en el selector y en `mj doctor`. Al lanzar se sigue
comprobando el entorno de ejecución, así que uno que desaparezca después de la
última comprobación se rechaza con su motivo.

Un entorno de ejecución que no quieres permanece desactivado con
`enabled = false`; la detección nunca vuelve a agregar un tipo que la máquina ya
tiene configurado, activado o no:

```toml
[targets.builder-docker]
enabled = false
kind = "docker"
machine = "builder"
```

Configuración → Entornos de ejecución tiene la misma casilla Activado. Un
entorno de ejecución desactivado se omite de todos los selectores y lo rechazan
el inicio, la reanudación y el traslado; las sesiones que ya están en él
siguen en ejecución. **prefix+shift+r** en el tablero refresca la capacidad de
los hosts y vuelve a comprobar lo que hay. También lo hace **Refrescar** en el
menú bajo el título Destinos del tablero (haz clic en el título, o pulsa `.`
mientras el panel tiene el foco). En ese mismo menú, **Agregar una máquina…**
pide la dirección SSH de una máquina nueva, **Entornos de ejecución…** abre
Configuración → Entornos de ejecución y **Máquinas…** abre Configuración →
Máquinas. El comando opcional `mj doctor --smoke` prueba la creación y la
eliminación de contenedores.

## Matriz de capacidades

| Entorno de ejecución | Máquina | Límite de aislamiento | Proyecto de la nueva sesión | Directorios adicionales | Elección de recursos | Ciclo de vida del destino |
| --- | --- | --- | --- | --- | --- | --- |
| `bare` | `local` (máquina controladora Linux, macOS o Windows nativo) | ninguno | Directorio local existente, opcionalmente un clon de Git aislado | no | los del host | La máquina y el directorio elegido por el usuario persisten; un clon gestionado se archiva y se retira al suspender. |
| `bare` | una máquina `ssh` (host Linux remoto con nombre) | ninguno más allá del host o la cuenta | Directorio Git remoto existente, opcionalmente un clon aislado | no | los del host | El host y el directorio elegido por el usuario persisten; el clon gestionado y las áreas de preparación se retiran al suspender. |
| `podman` | `local` (Linux, WSL2 o Windows nativo con una máquina Podman) | contenedor sin root | Bundle | montajes de copia en escritura o de solo lectura | CPU y memoria | El contenedor y el almacenamiento del espacio de trabajo se eliminan tras una detención verificada. |
| `podman` | una máquina `ssh` Linux | contenedor sin root | Bundle | montajes de copia en escritura o de solo lectura en el host remoto | CPU y memoria | El contenedor remoto y el almacenamiento del espacio de trabajo se eliminan tras una detención verificada. |
| `docker` | `local` con un daemon de Docker para Linux (incluida una VM en macOS, o Docker Desktop en Windows nativo), o una máquina `ssh` | contenedor de Docker | Bundle | vistas OverlayFS de copia en escritura o de solo lectura | CPU y memoria | El contenedor y el volumen gestionado del espacio de trabajo se eliminan tras una detención verificada. |
| `apple-container` | `local` (macOS 26+ con Apple silicon) | VM de Apple container | Bundle | montajes de solo lectura | CPU y memoria | El contenedor se elimina tras una detención verificada. |
| `apple-container` | una máquina `ssh` (macOS 26+ con Apple silicon) | VM de Apple container en el Mac remoto | Bundle | montajes de solo lectura en el host remoto | CPU y memoria | El contenedor remoto se elimina tras una detención verificada. |

«Detención verificada» significa que Mjolnir ha creado un archivo de
recuperación y ha comprobado su SHA-256 en el controlador antes de desmontar el
recurso. Consulta [Durabilidad y recuperación](/es/durability/).

## Versiones de los harness

Mjolnir instala y guarda en caché sus entornos de ejecución de harness fijados
para cada sesión bare, en esta máquina, en una máquina SSH y en una instancia
EC2. Cada sesión usa una copia preparada de los archivos de la lista de
permitidos y las credenciales del perfil seleccionado, mientras que su entorno
de ejecución se gestiona con independencia
de comandos como `codex` instalados para el uso nativo en el terminal. Los
contenedores usan los entornos de ejecución que proporciona su imagen.

Los workers nuevos usan las versiones incluidas en tu compilación de Mjolnir.
Actualiza el worker de una sesión existente para adoptar esas versiones; los
workers en ejecución conservan su entorno de ejecución actual hasta que se
actualizan.

## Política de ejecución

Mjolnir selecciona el comportamiento de aprobación según el entorno de ejecución
y luego lo traduce a los controles del harness elegido. *Guardian* significa
que el agente pregunta (o un revisor automático decide) antes de las acciones
arriesgadas; *yolo* significa que puede actuar sin preguntar, lo que solo es
seguro dentro de un sandbox:

| Entorno de ejecución | Política efectiva |
| --- | --- |
| `bare` en `local` | Conservar las aprobaciones configuradas del perfil y el harness. |
| `bare` en una máquina SSH, `permissions = "guardian"` | Conservar las aprobaciones configuradas. |
| `bare` en una máquina SSH, `permissions = "yolo"` | Sin restricciones. |
| Todos los entornos de ejecución de contenedores | Sin restricciones dentro del límite de aislamiento. |

La traducción sin restricciones es `agent-full-access` en Codex,
`bypassPermissions` con su sandbox desactivado en Claude Code, `auto` en Kimi
Code, aprobar siempre con su sandbox desactivado en Grok Build y
`"permission": "allow"` en `opencode.json` en OpenCode. DSH selecciona
`permission_mode` `allow` de dsh-acp. Todos ellos aprueban todas las acciones;
el modo de Kimi se llama `auto`, pero no es un guardián que seleccione según el
riesgo.
Muse, en cambio, prepara `:ask-me`, selecciona las aprobaciones `allowAll`,
desactiva la revisión automática de muse-acp y desactiva solo el sandbox
(`--disable-sandbox`), de modo que se ejecuta sin comprobaciones de permisos,
como los demás. El guardián de Muse en los destinos sin aislamiento es esa misma
revisión con el sandbox activado.

Codex, Claude Code, Grok Build, Muse Code y Antigravity llevan su propio
guardián a los destinos sin aislamiento. El guardián de Claude Code es su modo
Auto, salvo que el perfil establezca
[`claude_permission_mode`](/es/profiles/#elegir-el-modo-de-permisos-de-claude)
en Accept edits o Manual. Kimi Code pregunta antes de usar herramientas según
sus reglas de permisos, OpenCode pregunta antes de cada llamada a herramienta
que pueda llegar fuera del espacio de trabajo (un hook que agrega Mjolnir; el
valor predeterminado propio de OpenCode no pregunta nada) y DSH, con
`permission_mode` `ask` de dsh-acp, pregunta antes de cada escritura, comando y
llamada a herramienta MCP. Ninguno de los tres tiene sandbox ni revisor propio,
así que el [guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir) revisa
cada una de esas solicitudes en una sesión del mismo harness y modelo que solo
puede leer, y te pasa la solicitud cuando no puede decidir. Lee
[Límites de seguridad](/es/security/) antes de elegir un destino sin aislamiento
o `yolo`.

## Entornos de ejecución bare

Un entorno de ejecución bare selecciona un directorio de proyecto absoluto
existente en lugar de un bundle. Un entorno de ejecución bare local acepta una
carpeta simple; uno bare por SSH requiere un proyecto Git. Los entornos de
ejecución bare no aceptan directorios adicionales adjuntos ni el dimensionamiento
de recursos de los contenedores.

Para empezar algo nuevo, introduce una carpeta que todavía no exista y
selecciona **Crear aquí un nuevo repositorio de GitHub**. Consulta
[Empezar un proyecto desde cero](/es/workspaces-bundles/#empezar-un-proyecto-desde-cero).

En `local`, ese directorio no tiene por qué ser una copia de trabajo de Git,
Git no tiene por qué estar instalado y un repositorio nuevo no necesita su
primer commit. Una carpeta así es un proyecto por derecho propio, identificado
por su ruta, y toda la sesión trabaja en ella. Nada de ella se captura en un
punto de control y ninguna restauración toca sus archivos, porque la carpeta te
pertenece a ti y no a una copia de trabajo gestionada. Sigue siendo necesaria
una copia de trabajo de Git con commits siempre que Mjolnir tenga que clonar o
mover el proyecto a un espacio de trabajo de bundle, y en los destinos SSH, que
identifican un proyecto por el repositorio que comparte con sus sesiones.

La revisión captura los cambios del historial de Git, así que una sesión en un
directorio local sin una copia de trabajo con commits se crea con la revisión
desactivada. La página de revisión de Nueva sesión lo indica antes de que la
crees, `mj new` imprime el mismo aviso y `/review status` en la sesión da el
motivo. `/review` informa de que no tiene cambios de Git que capturar.

Se requiere Git 2.39.5 o posterior en el controlador y en los destinos bare por
SSH. `mj doctor` comprueba ambas ubicaciones. La revisión previa al push no
puede revisar trabajo fusionado cuando Git es más antiguo.

### Bare en esta máquina

```toml
[targets.localhost]
kind = "bare"
```

`machine` vale `local` de forma predeterminada, así que se omite.

El directorio debe existir localmente. Para un proyecto Git, la revisión final
ofrece **Crear una copia de trabajo aislada**. Está marcada de forma
predeterminada para una copia de trabajo principal y desmarcada para un árbol de
trabajo vinculado existente; puedes cambiar cualquiera de las dos opciones.
Cuando está marcada, Mjolnir crea una copia de trabajo independiente en
`.mj/clones/<session-id>` como clon independiente, que empieza en la rama
predeterminada del remoto (o en la rama actual del origen cuando no hay remoto)
y conserva el subdirectorio seleccionado. Sus commits y cambios de rama no
mueven las referencias de la copia de trabajo de origen.
Los cambios sin commit del origen se quedan en la copia de trabajo de origen.

Desmárcala para usar directamente el directorio seleccionado. La elección se
mantiene al detener y reanudar. Los directorios simples se usan directamente,
con la casilla desactivada.

El entorno bare local se ejecuta en un controlador Linux, macOS o Windows nativo.
Usa el `mj-worker` nativo instalado junto a `mj` (`mj-worker.exe` en Windows),
así que no necesita ningún worker de Linux. Los destinos de contenedor y remotos
siguen necesitando un worker estático de Linux; consulta
[Instalar](/es/install/). Una sesión bare local en un controlador Windows puede
crear, suspender, reanudar y retirar un clon gestionado en
`.mj/clones/<session id>`; un host Windows al que se accede por SSH sigue
ejecutándose solo en la copia de trabajo seleccionada.

No hay aislamiento de procesos, de sistema de archivos ni de red entre el
harness y tu cuenta del controlador. El harness se ejecuta desde una copia
preparada del directorio personal del perfil configurado, como en todos los
destinos, pero esa copia solo aísla su propio estado: el harness puede seguir
leyendo todo tu directorio personal, incluido el directorio personal del
perfil. Usa este destino solo cuando confíes tanto en el agente como en su
configuración de aprobaciones.

### Bare en una máquina SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

El asistente valida un directorio Git existente en el host remoto. En ese host
se aplican la misma opción **Crear una copia de trabajo aislada** y los mismos
valores predeterminados. La máquina remota persiste entre sesiones. Los clones
creados por Mjolnir y las áreas de preparación del worker y del perfil tienen un
ciclo de vida gestionado; un árbol de trabajo vinculado que hayas seleccionado
tú sigue siendo tuyo. `workspace_prefix` controla una ruta independiente por
sesión para el ciclo de vida y la limpieza, no el proyecto seleccionado ni la
ubicación de su árbol de trabajo vinculado.

El host no necesita un puente de harness preinstalado. Los workers instalan y
reutilizan, en la caché del usuario remoto, la versión exacta del harness fijada
por Mjolnir; también se puede reutilizar un `dsh-acp` compatible que ya esté en
el `PATH`. Los harness basados en Node reutilizan un entorno de ejecución de
Node.js compatible del host; DSH requiere Node.js 24.9 o posterior, y Mjolnir
proporciona un Node.js 24.24.0 gestionado cuando hace falta. Kimi, Grok, Muse y
OpenCode se instalan a partir de artefactos con suma de comprobación verificada
que descarga Mjolnir; no requieren `curl`, `tar` ni un instalador del proveedor
basado en shell. Mjolnir nunca usa sudo para agregar estos requisitos previos ni
recurre a otro ejecutable de harness del `PATH` remoto.

`permissions` acepta `guardian` o `yolo` y su valor predeterminado es
`guardian`. Los campos de conexión SSH de la máquina incluyen `identity_file` y
`extra_args`. Consulta [SSH y SSH Podman](/es/ssh/) para los requisitos previos
del host, las comprobaciones de conexión y la limpieza del espacio de trabajo.

## Destinos de contenedor

Todos los destinos de contenedor usan una imagen y aceptan opcionalmente
`pull_policy`, `platform`, `cpus`, `memory` y el `environment` del destino. Si
se omite `image`, usan `ghcr.io/brokkai/mjolnir/session-base:latest`, la imagen
de sesión predeterminada de Mjolnir basada en Ubuntu 24.04, con Node.js y los
harness de agentes fijados preinstalados. Mjolnir instala el worker en cada
sesión. Después de clonar, el paso **Instalar las herramientas del proyecto**
usa mise para instalar las herramientas declaradas por el repositorio, incluidas
las versiones de `rust-toolchain.toml` y `.nvmrc`.

Usa [Entornos de proyecto](/es/project-environments/) para declarar las
herramientas y `mj image build` para publicar una imagen con esas herramientas
ya instaladas. La asignación de una imagen de proyecto sustituye la imagen del
destino para su plataforma. Consulta [Destinos de contenedor](/es/containers/) e
[Imágenes personalizadas](/es/custom-images/).

### Podman

```toml
[targets.podman]
kind = "podman"
```

Podman sin root 4.0 o posterior se ejecuta en Linux o WSL2, y en Windows nativo mediante una máquina Podman. Es el único entorno de ejecución con almacenamiento del espacio de trabajo configurable:
un volumen con nombre de forma predeterminada, la capa del contenedor o una ruta
del host gestionada mediante un programa auxiliar que proporciona el operador.
No se admiten Podman con root ni una conexión remota configurada
manualmente; en Windows, Mjolnir usa por sí mismo la conexión sin root de la
máquina. Consulta [Podman](/es/podman/).

### Docker

```toml
[targets.docker]
kind = "docker"
```

Docker requiere un daemon Linux accesible. Mjolnir es dueño de un volumen
gestionado para el espacio de trabajo de la sesión y usa volúmenes OverlayFS
gestionados para los directorios adicionales escribibles. No se acepta la
sustitución `workspace_storage` de Podman. Consulta [Docker](/es/docker/).

### Apple container

```toml
[targets.apple]
kind = "apple-container"
platform = "linux/arm64"
```

La CLI `container` de Apple requiere Apple silicon y macOS 26 o posterior.
Los directorios adicionales se montan en solo lectura; no están disponibles las
vistas OverlayFS escribibles ni las sustituciones del almacenamiento del espacio
de trabajo de Podman. Consulta [Apple container](/es/apple-container/).

Un entorno de ejecución `apple-container` en una máquina `ssh` se ejecuta en ese
Mac. Así, un controlador Linux, o un Mac con Intel, puede llegar al Mac con
Apple silicon que tiene al lado:

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Configuración › Entornos de ejecución ofrece ese entorno de ejecución cuando el
sondeo encuentra macOS 26 o posterior con Apple silicon y una instalación de
Apple container que funciona. Mjolnir inicia un servicio detenido al lanzar una
sesión.

### Podman en una máquina SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"

[targets.remote-podman]
kind = "podman"
machine = "builder"
```

La máquina contiene la conexión SSH; el entorno de ejecución contiene todos los
campos de contenedor de Podman. El contenedor y cualquier volumen del espacio de trabajo están en el host remoto. Por tanto, los orígenes de los
directorios adicionales son rutas de ese host remoto, no rutas del controlador.
Consulta [SSH y SSH Podman](/es/ssh/).

Podman requiere un host Linux. En un Mac al que se llega por SSH, usa Docker o
Apple container. Mjolnir agrega los directorios de `/etc/paths`, `/etc/paths.d`
y el prefijo de Homebrew para Apple silicon después del propio `PATH` de la
sesión SSH, para que esos comandos estén disponibles sin editar los archivos de
inicio del shell.

## AWS EC2

Crea un host de Podman persistente con `mj ec2 create <instance-type> --zone us-east-1a --cpus 4 --memory-gib 8`.
Agrega una máquina SSH y un destino Podman. Las sesiones comparten ese host y su
caché de compilación; cerrar una sesión elimina su contenedor.
`mj ec2 list --region us-east-1` lista los hosts gestionados y
`mj ec2 destroy <name> --region us-east-1` termina uno.
Consulta [AWS EC2](/es/aws/) para las opciones de almacenamiento, ZFS, red y
ciclo de vida.

## Bundles, clones y raíces del espacio de trabajo

Los destinos gestionados —Podman, Docker, Apple container, Podman por SSH,
Docker por SSH, Apple container por SSH— clonan un bundle configurado en un
nuevo espacio de trabajo de sesión. `primary_repo` es el directorio de trabajo
del agente y cada uno de los demás repositorios es una raíz adicional del
espacio de trabajo de ACP. Cada repositorio clona la rama predeterminada de su
remoto de fetch de red. Una ruta `local` del lado del controlador solo aporta
sus direcciones de red configuradas para fetch y push; no se crea ninguna
conexión de Git de vuelta a esta copia de trabajo.

Las sesiones bare locales y por SSH, en cambio, eligen un directorio de proyecto
existente. Una sesión aislada de un solo repositorio puede moverse a un árbol de
trabajo local sin aislamiento cuando su repositorio de origen está disponible y
contiene el historial que el archivo necesita.

Una sesión local puede moverse o reanudarse en sentido contrario, en un destino
aislado, cuando su copia de trabajo es una copia de trabajo de Git completa en
esta máquina con un remoto de red (`https` o `ssh`). El destino clona ese remoto
y los commits sin push, los archivos preparados, sin preparar y sin seguimiento
de la sesión se restauran sobre el clon. Una copia de trabajo sin remoto de red
solo puede usarse con bare: agrega un remoto (`git remote add
origin <url>`) o sigue reanudando en un destino bare. Un subdirectorio de una
copia de trabajo, una copia de trabajo alojada por SSH y un bundle de varios
repositorios no pueden convertirse en una copia de trabajo en ninguno de los dos
sentidos. Una carpeta local simple no tiene ningún repositorio del que clonar,
así que también solo puede usarse con bare.

Muse Code admite una sola raíz del espacio de trabajo de ACP, así que requiere
un bundle de un solo repositorio o un único directorio de proyecto bare
existente, sin directorios adicionales. Consulta
[Espacios de trabajo y bundles](/es/workspaces-bundles/) para la validación de
repositorios, el estado con cambios, la caché de Git y la memoria de proyecto.

## Directorios adicionales

Los flujos de nueva sesión y de reanudación del terminal pueden adjuntar
directorios que no forman parte del bundle. Cada directorio adjunto tiene un
origen absoluto, una ruta de destino absoluta, segura y única, y una opción de
solo lectura. La ruta de destino predeterminada es `/mnt/<source-name>`.

| Destino | Ubicación del origen | Solicitud de escritura |
| --- | --- | --- |
| Podman local | Host controlador | Vista superpuesta aislada de Podman. |
| Docker local | Host controlador | Volumen OverlayFS gestionado. |
| Apple container | Host controlador | Pasa a solo lectura. |
| Podman por SSH | Host de contenedores remoto | Vista superpuesta aislada de Podman. |
| Bare local/SSH | — | No compatible. |

En Podman y Docker, los sistemas de archivos NFS, SMB, FUSE, de la familia FAT
y las capas superpuestas existentes no pueden alojar de forma segura la capa
superpuesta solicitada. Mjolnir los detecta y fuerza el directorio adjunto a
solo lectura, indicando el motivo. Los orígenes deben ser rutas absolutas de
directorios, y las rutas de destino deben ser rutas absolutas seguras y únicas
sin recorrido hacia el directorio padre.

Los directorios adjuntos son estado de cada sesión en `mj.sqlite3`, no campos
del destino en `config.toml`. Se pueden cambiar para el siguiente entorno creado
explícitamente desde la
paleta de comandos (**prefix+:**) → **Configuración del contenedor**, donde se
admite. Consulta [Ciclo de vida de las sesiones](/es/sessions/).

## CPU, memoria y tamaño de las instancias

Para ver cuánta CPU, memoria y disco le quedan a cada host antes de lanzar,
ejecuta `mj hosts` (consulta la [referencia de la CLI](/es/cli-reference/)); el
panel Destinos muestra las mismas cifras.

Los valores `cpus` y `memory` de un destino de contenedor son valores de reserva
del backend para las solicitudes de inicio que no aportan una asignación
por sesión. El asistente del terminal no parte de ellos: empieza con el tamaño
recordado para ese host físico o con una base de 4 CPU y 8 GiB. Marcar
**Guardar como dimensionamiento predeterminado** en una sesión nueva convierte la elección
de esa sesión en el tamaño recordado para el host. El tamaño mínimo aceptado es
de 2 CPU y 4 GiB. La elección por sesión prevalece sobre el valor de reserva.
Más adelante, **Configuración del contenedor** edita la misma asignación en CPU
y GiB enteros.

Si solo cambias el tamaño, Mjolnir puede actualizar el contenedor Podman o Docker propio de la sesión sin despertar al worker en reposo. Al borrar el tamaño personalizado, se restaura el predeterminado del destino. Quitar los límites por completo o cambiar los directorios adjuntos puede requerir que confirmes el reemplazo del contenedor. Si la sesión no tiene contenedor, se aplicará la configuración al crear el siguiente. La capacidad del host se calcula según el tamaño aplicado.

El tipo de instancia del host EC2 se elige al crear el host. Los destinos bare
usan el host directamente y no tienen límite de recursos de Mjolnir.

Estas elecciones son controles de capacidad. Mjolnir suma los límites de CPU y
memoria de los contenedores activos que comparten un host físico y reserva una
quinta parte de la RAM física (al menos 2 GiB) para el sistema operativo. La
sobreasignación de CPU siempre produce una advertencia y el inicio
continúa. La sobreasignación de RAM también continúa con una advertencia en
Docker y Podman: los límites de cgroup son techos que un
contenedor inactivo no usa. Solo los destinos `container` de Apple tratan la RAM
como un compromiso firme, porque sus VM no devuelven a macOS la memoria
liberada. En esos destinos, la compresión, el swap y la memoria recuperable no
aumentan el presupuesto; un presupuesto no disponible o incompleto rechaza el
inicio. Crear, reanudar y mover comparten esta política. Mjolnir nunca
detiene ni suspende sesiones automáticamente.

## Política de descarga de imágenes

El `pull_policy` de los contenedores acepta:

| Valor | Comportamiento al lanzar |
| --- | --- |
| `auto` | Usar la imagen existente. Una imagen que falta se descarga cuando arranca el daemon; las etiquetas móviles elegibles también se refrescan cada hora. Apple la resuelve durante el aprovisionamiento. |
| `always` | Refrescar durante el inicio. |
| `newer` | Refrescar cuando el entorno de ejecución admite una comprobación de solo versiones más recientes; Docker lo trata como `always`. |
| `missing` | Descargar solo si no está. |
| `never` | No descargar nunca; fallar si no está. |

Refrescar una imagen no cambia los contenedores en ejecución. Las sesiones
nuevas usan la imagen refrescada; las existentes requieren
**Actualizar el contenedor y reiniciar…** y la confirmación explícita de la
pérdida de la capa escribible. Reiniciar conserva el contenedor y el sistema de
archivos actuales. Con `auto`, las referencias por digest siguen fijadas y las
etiquetas con versión siguen en caché: el daemon descarga cualquiera de ellas
una vez si el host no la tiene y después solo comprueba que sigue ahí. Una
imagen `localhost/` o `local/` no se puede descargar de un registro, así que,
si falta, se informa una sola vez como fallo en lugar de reintentarse con un
aviso cada hora. Solo `never` mantiene una imagen fuera de la descarga de
arranque del daemon.

## Entorno del destino frente a entorno del perfil

En los destinos de contenedor, `[targets.<id>.environment]` se convierte en el
entorno dentro del contenedor del destino. `[profiles.<id>.environment]`
configura el harness y el puente ACP. Las variantes de destino AWS y bare no
aceptan una tabla de entorno del destino, pero el entorno del perfil sigue
aplicándose a sus workers.

No escribas secretos en ninguna de las dos tablas como cadenas simples:
`config.toml` se copia y se lee como configuración normal. Escribe
`{ from_secret = "NAME" }` para leer el `secrets.toml` que está a su lado, o
`{ from_env = "NAME" }` para leer el entorno del daemon; consulta
[Secretos](/es/configuration/#secretos-secretstoml). Usa el flujo de inicio de
sesión del harness para las credenciales del proveedor y el flujo del token de
GitHub del controlador para el acceso a GitHub. Consulta
[Perfiles y harness](/es/profiles/).

Una entrada del entorno del destino con una cadena simple se pasa al motor de
contenedores como `--env`, así que el contenedor la registra. Una entrada que
nombra un secreto, no: el motor nunca ve su valor, así que `podman inspect` y
los registros de sesión del daemon solo guardan la referencia. Mjolnir lee el
secreto cada vez que se lanza un worker y lo entrega al worker, al harness y a
sus shells a través del `launch.json` privado de la sesión. Por tanto, un
secreto que rotes surte efecto en el siguiente Reiniciar de la sesión, y una
referencia que ya no se resuelve detiene ese inicio con un error que la
nombra.

Lo único a lo que no llega una entrada que procede de un secreto son los propios
comandos de aprovisionamiento de Mjolnir, que se ejecutan en el contenedor antes
de que exista su worker (instalar Git y clonar el proyecto). Pon como cadena
simple en la tabla un valor que esos comandos necesiten, como un ajuste de
proxy.

## Referencia completa de campos

Los ejemplos anteriores omiten intencionadamente los campos opcionales de
conexión y almacenamiento. Usa la [Referencia de configuración](/es/configuration/)
para todos los campos aceptados, los valores predeterminados exactos y las
restricciones de validación. Usa [Solución de problemas](/es/troubleshooting/)
cuando un destino parezca configurado pero falle su comprobación de doctor o su
inicio.
