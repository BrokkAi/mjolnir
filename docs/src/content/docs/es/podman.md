---
title: "Podman para Mjolnir"
description: "Instalación de Podman sin root, condiciones de verificación y soluciones para los destinos de contenedor de Mjolnir."
sourceHash: "49c9b93b066c"
---

Este es el contrato operativo para un host que ejecuta destinos Podman de
Mjolnir. Para encargar la tarea a un agente de código, ejecuta `mj doctor instructions --platform
linux` y `mj doctor --json`, y luego entrega al agente de código la página de instrucciones
junto con la salida de `mj doctor --json`. El host está listo
solo cuando se cumplen todas las condiciones de la sección Verificación que aparece más abajo: para
el mismo usuario sin privilegios que ejecutará el contenedor en Linux o WSL2.

Mjolnir admite Podman sin root **4.0.0 o posterior**. Podman 4 es el mínimo
porque Mjolnir se basa en el comportamiento de los espacios de nombres de usuario sin root y en las interfaces
de la CLI que comprueba (`podman info`). Podman 3.x no es un entorno de ejecución compatible
con Mjolnir.

## Plataformas

Mjolnir ejecuta Podman sin root en hosts Linux, incluidos WSL2 y los hosts Linux remotos
a los que se llega por SSH, y en Windows nativo mediante una máquina Podman (consulta Windows
nativo más abajo). Usa un entorno de ejecución Podman en una máquina SSH para ejecutar su
motor directamente ([SSH y SSH Podman](/es/ssh/)). En macOS, usa Docker o Apple
container.

Los contenedores de las sesiones nuevas se ejecutan con el uid y el gid `0:0` en la asignación sin root
predeterminada de Podman. El uid 0 del contenedor corresponde a la cuenta que ejecuta Mjolnir, así que los archivos escritos
en los montajes bind del host pertenecen a esa cuenta. Mjolnir establece `HOME=/home/hel` al
crear estos contenedores, en coincidencia con el directorio personal configurado en la imagen de referencia.
Las credenciales y los perfiles de los harness siguen preparados en
`/var/lib/hel/profiles/<session>`. No reasigna ni hace chown de las capas de la imagen.
El shell de inicio de sesión de root de Claude puede resolver `HOME=/root` a partir de la entrada de root en passwd.
El aprovisionamiento guarda la configuración de Git heredada en `/home/hel/.gitconfig`. El
archivo `GIT_CONFIG_GLOBAL` global de la sesión del worker incluye esa ruta de forma absoluta,
así que Git ve la configuración en ambos contextos de shell, sea cual sea HOME. Mjolnir
guarda la ruta incluida con la configuración de inicio del worker, de modo que se vuelve a aplicar
cuando un worker se reinicia, se reanuda o se actualiza.

Los contenedores detenidos creados por versiones anteriores conservan su espacio de nombres de usuario
original, el usuario configurado en la imagen y HOME. Mjolnir omite `--user` en los comandos
`podman exec` normales para que Podman use ese usuario guardado del contenedor al reanudarlos.
Su configuración de Git heredada permanece en la configuración global de Git del usuario configurado.
La configuración de su worker incluye `/home/hel/.gitconfig` por ruta absoluta,
así que el shell de inicio de sesión de root de Claude puede seguir leyendo esa configuración. Solo los contenedores nuevos
usan la identidad root de la asignación predeterminada.

## Windows nativo

En Windows nativo, Podman ejecuta los contenedores en una máquina virtual, llamada
máquina Podman, que usa WSL2. El destino `podman` integrado funciona con ella. No
necesitas ninguna máquina SSH ni una distribución de Linux propia.

1. Instala [Podman Desktop](https://podman-desktop.io/) o Podman para Windows.
2. Crea e inicia una máquina, en Podman Desktop o con `podman machine init`
   y `podman machine start`.
3. Ejecuta `mj doctor` y luego `mj doctor --smoke`. El segundo comando descarga la
   imagen de sesión en la máquina y ejecuta un contenedor de prueba.

Mjolnir usa la conexión sin root de la máquina, como
`podman-machine-default`, incluso cuando la máquina se creó con root y su
conexión predeterminada es `podman-machine-default-root`. Define
`CONTAINER_CONNECTION` en los comandos de Podman que ejecuta y no cambia ninguno de
tus ajustes de Podman. Para usar otra máquina, define `CONTAINER_CONNECTION` con
la conexión sin root de esa máquina. Deja `CONTAINER_HOST` sin definir: Mjolnir
rechaza un motor que no pueda asociar a una máquina Podman de este equipo.

Un directorio que adjuntas a una sesión se comparte con la máquina y se monta
con copia en escritura, de modo que los cambios hechos en el contenedor no llegan
a la carpeta de Windows. La caché de clones de Git (descrita más abajo) se conserva
en Windows, en `.cache\mjolnir\git` dentro de tu perfil de usuario.

## Cómo usa Mjolnir Podman

Para un destino como:

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
```

Mjolnir invoca la CLI `podman` como el usuario que ejecuta Mjolnir; no usa
`sudo` ni un socket de Podman compartido. Antes de cada sesión de Podman y mientras
`mj doctor` evalúa Podman, Mjolnir realiza estas comprobaciones rápidas del entorno de ejecución:

```console
podman --version
podman info --format json
```

La segunda comprobación lee `host.security.rootless` y `host.idMappings.uidmap`.
Mjolnir rechaza un motor que indica `serviceIsRemote`, porque el destino
registraría contenedores en otro host. La comprobación previa por SSH verifica que sea Linux
antes de ejecutar los comandos de Podman.

Para una sesión, Mjolnir inicia un contenedor desacoplado y etiquetado a partir de la imagen
configurada, usa `podman exec` para los comandos del worker, de Git, del harness y del clon, y
monta un volumen con nombre dedicado en `/workspace/<session id>` y un volumen temporal privado
respaldado en disco aparte en `/tmp`. El directorio padre `/workspace`
permanece en la capa overlay con escritura del contenedor; las sesiones antiguas cuyo
espacio de trabajo registrado es `/workspace` conservan esa ubicación de montaje. `/tmp` tiene el modo
1777 y su contenido se excluye de los puntos de control. Cada sesión obtiene un volumen
distinto, así que las compilaciones concurrentes nunca comparten un directorio target de Cargo. Al detenerse,
Mjolnir primero toma y verifica el punto de control, detiene exactamente ese contenedor y
marca la sesión como detenida. Después elimina el contenedor, los volúmenes del espacio de trabajo y temporales, y
la instantánea de la caché de Git en una operación supervisada en segundo plano. Por tanto, una eliminación lenta del almacenamiento
no mantiene la sesión lógicamente en ejecución, y la fase de limpieza actual
sigue visible. Este comportamiento predeterminado no requiere ningún servicio adicional en el host ni ningún asistente privilegiado.

Las actualizaciones del daemon se vuelven a conectar a los workers compatibles y dejan en su sitio los contenedores existentes,
el almacenamiento de los espacios de trabajo, los archivos temporales y las cachés de compilación. **Reiniciar el agente**
reinicia el worker y el harness dentro del mismo contenedor, conservando su
sistema de archivos aunque hayan cambiado la imagen configurada o la configuración del contenedor.
Las sesiones nuevas usan la imagen configurada.

Elige **Actualizar el contenedor y reiniciar…** en el menú de la sesión, o la
alternativa de actualización del cuadro de diálogo Reiniciar, para sustituir explícitamente un contenedor. La
confirmación muestra la imagen actual y la de destino. Los montajes independientes existentes
del espacio de trabajo y de la caché se vuelven a montar; nunca se reconstruyen a partir de un
punto de control. El estado de la capa con escritura del contenedor, incluidos los paquetes
instalados a mano, puede perderse. Un punto de control no conserva todo el
entorno. El diario privado del worker y el estado del harness se transfieren para que
el trabajo aceptado y el estado de la conversación sobrevivan.

Las actualizaciones solicitadas durante el trabajo esperan a la reserva atómica de inactividad del worker.
La solicitud pendiente sobrevive al reemplazo del daemon y se puede cancelar antes de que
empiece el reemplazo. El origen detenido se conserva hasta que el worker de reemplazo
está listo. Un reemplazo fallido conserva su almacenamiento y su intención de recuperación duradera.

La operación admite los contenedores propios de Podman/Docker, locales y por SSH, cuyo
espacio de trabajo está en un volumen con escritura o en un montaje bind. Un espacio de trabajo guardado solo en la
capa del contenedor, los montajes transitorios de copia en escritura, los contenedores hijos prestados y
las configuraciones del motor no admitidas producen un rechazo por conservación antes de que se detenga el worker.
En particular, una sesión de Docker predeterminada con su espacio de trabajo en la
capa del contenedor no puede usar esta vía de actualización. Los contenedores de Apple no se admiten.
Los sandboxes de Nitro (`kind = "nitro"`) sí se admiten: el disco raíz del sandbox se
sustituye in situ por un clon de la nueva imagen, se conservan sus volúmenes del espacio de trabajo y de `/tmp`,
y el disco raíz antiguo permanece en el host hasta que el nuevo worker
está listo. No hay ninguna alternativa destructiva.

Previsualiza y pon en cola desde la CLI:

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

`workspace_storage` puede sustituir esa política en un destino Podman:

```toml
# Default; this line can be omitted.
workspace_storage = { kind = "podman-volume" }

# Legacy workspace behavior: keep the workspace in the container writable layer.
workspace_storage = { kind = "container-layer" }
```

El modo de capa del contenedor existe por compatibilidad; `/tmp` sigue teniendo almacenamiento
temporal nativo. Hace que `podman rm` borre
todo el árbol del espacio de trabajo y, por tanto, puede hacer que la limpieza sea lenta después de
compilaciones grandes.

### Almacenamiento opcional de espacios de trabajo gestionado por el host

Los hosts con borrado rápido nativo de datasets pueden optar por un pequeño protocolo de asistente.
Por ejemplo,
[`mj-zfs-workspace-helper.sh`](https://github.com/BrokkAi/mjolnir/blob/master/examples/mj-zfs-workspace-helper.sh), del repositorio, crea
un dataset hijo de ZFS por sesión. Cópialo en una ruta del host que pertenezca a root, edita su
dataset fijo y sus raíces de montaje, y concede al usuario de Podman sudo sin contraseña solo para
ese comando auxiliar. Luego configura el destino con la raíz de montaje
y el argv del asistente:

```toml
workspace_storage = { kind = "host-helper", root = "/mnt/nvme/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-zfs-workspace-helper"] }
```

Mjolnir invoca `HELPER create RESOURCE`, `HELPER status RESOURCE` y
`HELPER destroy RESOURCE`. El ejemplo valida el nombre determinista del recurso
y limita todas las operaciones a raíces fijas; es un ejemplo y no
un componente instalado. El directorio que crea el asistente se monta como el
espacio de trabajo completo de la sesión en su ruta registrada, no como una caché de Cargo compartida.
El almacenamiento temporal sigue siendo un volumen aparte gestionado por Podman y no requiere
ningún cambio en el asistente.

El valor predeterminado `pull_policy = "auto"` inicia una sesión a partir de la imagen que el host
ya tiene, y solo descarga cuando el host no tiene ninguna copia. En lugar de descargar
durante un inicio, el daemon ejecuta `podman pull` para cada imagen remota `:latest`
una vez por hora y luego `podman image prune -f`, lo que mantiene al día las etiquetas móviles en caché
y elimina las capas huérfanas. El primer inicio sigue esperando si la imagen no se ha
descargado. Las etiquetas con versión y las
locales se quedan en caché, y una imagen fijada por digest nunca se sustituye. Establece `pull_policy`
en `always`, `newer`, `missing` o `never` para sustituir esa deducción; `always`
y `newer` también descargan durante el inicio. La política `newer` de Podman conserva una
imagen en caché cuando su registro no está disponible temporalmente.
`mj doctor --smoke` además crea un contenedor desechable a partir de la imagen configurada,
ejecuta `true` en él y lo elimina. Las comprobaciones rápidas del entorno de ejecución en sí nunca
descargan una imagen; la descarga se produce en el refresco en segundo plano del daemon, o durante el
aprovisionamiento cuando el host no tiene ninguna copia de la imagen o el destino establece una política
`always` o `newer` explícita.

### Caché de clones de Git

Para los bundles respaldados por GitHub, Mjolnir mantiene espejos de objetos bare en
`~/.cache/mjolnir/git/mirrors` en el host de Podman. Un inicio refresca el espejo,
crea una instantánea local específica de la sesión en `~/.cache/mjolnir/git/sessions`
y monta solo esa instantánea, en solo lectura, en el contenedor. El clon normal
la usa entonces como referencia de objetos de Git, lo que evita descargar repetidamente los objetos
y conserva el comportamiento de la imagen al crear la copia de trabajo. Los archivos de objetos de Git son
inmutables, así que las instantáneas locales pueden compartirlos con enlaces duros; no se requieren
permisos de reflink del sistema de archivos ni de ZFS.

Los inicios concurrentes comparten un mismo refresco del espejo cuando se solapan. Cada inicio fija su
propia instantánea local antes de liberar el bloqueo del espejo y luego compila cualquier
bundle con historial limitado y establece los permisos de la instantánea de forma independiente. Un bundle
lento no bloquea otros inicios, y el desalojo de la caché no puede eliminar objetos
de una instantánea que ya se está preparando.

La caché es oportunista. La falta de Git en el host, los problemas de autenticación o un
fallo al preparar la caché producen un aviso de inicio y se recurre al
clon normal dentro del contenedor. Un primer fallo de caché sigue descargando el espejo
completo; los inicios posteriores solo obtienen las actualizaciones. Mjolnir elimina las instantáneas de sesión después
del contenedor al que pertenecen y poda los espejos que llevan 30 días sin usarse, y luego aplica un
límite flexible de 20 GiB por uso menos reciente. Los directorios de la caché son privados del
usuario de Podman, porque pueden conservar objetos de repositorios privados. Puedes
eliminar `~/.cache/mjolnir/git/mirrors` mientras ningún inicio lo esté actualizando; no elimines
el directorio `sessions` mientras haya contenedores gestionados en ejecución.

`mj doctor --json` ejecuta esas dos comprobaciones solo cuando existe un entorno de ejecución Podman
local, y luego comprueba `podman image exists` para cada imagen configurada. `mj doctor --json --smoke` sustituye esa comprobación de presencia
por la prueba completa y desechable de run/exec/remove, de modo que automatiza
las secciones 3 y 4 de Verificación para cada imagen configurada.

Un entorno de ejecución Podman en una máquina SSH recibe las mismas comprobaciones y la misma prueba de humo, cada una
envuelta en una llamada `ssh` no interactiva al host configurado. Todas las
soluciones de más abajo se aplican entonces en ese host remoto, como el usuario con el que SSH
inicia sesión. Las comprobaciones se ejecutan en `mj doctor` y cuando pruebas el
destino en el panel Destinos del tablero. Antes de cada sesión en una máquina SSH,
Mjolnir solo comprueba que el host responde por SSH y supone que Podman sigue allí
tal como lo encontraron esas comprobaciones, así que vuelve a ejecutar `mj doctor` después de cambiar Podman en
ese host.

Un entorno de ejecución así también recibe una segunda comprobación, `Host limits for target
<id>`, para los límites del host que provocan fallos cuando se inician muchas sesiones
a la vez. Indica cuántas claves del kernel tiene el usuario de inicio de sesión SSH frente a su
cuota en `/proc/key-users`, porque cada contenedor ocupa un llavero de sesión
y `podman run` falla con `crun: create keyring` en cuanto se agota la cuota; corrígelo
en el host aumentando `kernel.keys.maxkeys` y `kernel.keys.maxbytes`
con sysctl. También indica `fs.inotify.max_user_instances`, que limita las
instancias de inotify que el único usuario de inicio de sesión puede tener para todos los contenedores sin root a la
vez; por debajo del valor de flota de mj, 8192 (el predeterminado de Ubuntu es 128), muestra una advertencia,
porque los observadores de archivos fallan entonces con `Too many open files`. Aumenta ambos con
sysctl; los hosts que crea mj reciben `/etc/sysctl.d/90-mj-limits.conf` de
`mj ec2 create` o `mj ec2 tune`. También indica el valor de `MaxStartups` establecido en
`/etc/ssh/sshd_config` o en un archivo drop-in legible, que limita cuántas
conexiones sin autenticar acepta sshd a la vez; auméntalo ahí y recarga
sshd si el aprovisionamiento ve conexiones cortadas. Doctor lee los archivos en lugar
de ejecutar `sshd -T`, que necesita root, así que indica cuándo un drop-in no se
pudo leer en lugar de suponer el valor predeterminado de sshd.

Los destinos de sesión usan de forma predeterminada `ghcr.io/brokkai/mjolnir/session-base:latest`,
la imagen de sesión predeterminada de Mjolnir basada en Ubuntu 24.04, con Node.js y los
harness de agentes fijados y preinstalados. Usa
`mj image build` para compilar una imagen por bundle a partir de la receta de mise del proyecto.

Para el modo de daemon en contenedor, Mjolnir publica `ghcr.io/brokkai/mjolnir/daemon`
para `linux/amd64` y `linux/arm64`. Master publica `:latest` y cada
versión publica su propia etiqueta de versión. Para compilar desde una copia del código, ejecuta:

```console
scripts/build-daemon-image.sh podman
```

Establece `[daemon] image` en `localhost/mjolnir/daemon:dev` para usar la compilación local.

## Instalar Podman sin root

Ejecuta todos los comandos `podman` siguientes como el usuario normal de Mjolnir. No les antepongas
`sudo`.

### Debian y Ubuntu

En Debian 12 o en Ubuntu 22.04 y posteriores, instala Podman y los binarios auxiliares
para el modo sin root con:

```console
sudo apt update
sudo apt install -y podman uidmap slirp4netns ca-certificates
```

Las versiones más antiguas de las distribuciones pueden empaquetar Podman 3.x. El comando de verificación
de más abajo es el que manda: si indica una versión inferior a 4.0.0, actualiza a una versión de Debian/Ubuntu
con soporte vigente o instala un paquete de Podman 4+ compatible con la distribución
antes de usar Mjolnir.

### Fedora

Instala Podman y los paquetes que proporcionan la asignación y la red sin root:

```console
sudo dnf install -y podman shadow-utils slirp4netns ca-certificates
```

### Asignar rangos de UID y GID subordinados

Los contenedores sin root necesitan un rango subordinado para el usuario de Mjolnir **tanto** en
`/etc/subuid` como en `/etc/subgid`. Primero revisa las entradas actuales:

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
```

Si alguno de los comandos no produce salida, un administrador debe asignar un rango sin usar.
En una máquina nueva en la que `100000-165535` no esté ya asignado, este comando
crea un rango de 65 536 ID para el usuario actual:

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
```

No reutilices ese rango de ejemplo si pertenece a otra cuenta; elige un
rango distinto que no se solape, según la política de cuentas del host. Cierra
por completo la sesión de inicio y vuelve a iniciar sesión después de cambiar cualquiera de los dos archivos. Luego ejecuta:

```console
podman system migrate
```

## Verificación

Cada comando de esta sección es una condición que debe cumplirse. Resuelve cualquier fallo antes de ejecutar Mjolnir.
Ejecútalos a mano para diagnosticar un host; `mj doctor --json --smoke` comprueba
las secciones 1 a 4 para cada destino configurado e informa de los mismos fallos
con una solución exacta.

### 1. Podman está instalado y es compatible

```console
podman --version
```

Resultado esperado: la versión indicada es 4.0.0 o posterior. Por ejemplo,
`podman version 5.4.2` y `podman version 4.0.3` pasan; `3.x` falla. Actualiza
Podman como se describe más arriba.

### 2. El modo sin root y las asignaciones subordinadas funcionan

En Linux y WSL2:

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman info --format json
```

Resultado esperado:

- `podman info` indica `"rootless": true` en `host.security`.
- Las entradas de `host.idMappings.uidmap` asignan el ID de contenedor `0` y al menos un
  ID adicional (normalmente una primera entrada para el ID `0` seguida de una entrada
  que empieza en el ID `1` con un rango grande). Por ejemplo:

  ```json
  [
    { "container_id": 0, "host_id": 1000, "size": 1 },
    { "container_id": 1, "host_id": 100000, "size": 65536 }
  ]
  ```

- En Linux y WSL2, ambos comandos `grep` imprimen una entrada para el usuario actual.

Mjolnir ejecuta `podman info` por sí mismo antes de cada sesión de Podman local. Comprueba
las mismas dos cosas, lo que detecta un inicio de sesión o una máquina sin un rango
subordinado utilizable. Si `podman info` indica el modo con root o no puede conectarse, consulta
«Podman indica el modo con root o no puede conectarse» en «Fallos habituales y
soluciones exactas», más abajo.

### 3. La imagen del entorno de ejecución configurada está disponible

Establece `IMAGE` con la imagen que usa el destino. El ejemplo usa la predeterminada:

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
podman pull "$IMAGE"
podman image exists "$IMAGE"
```

Ambos comandos deben terminar con código cero. Para una imagen compilada localmente, usa
`podman image exists "$IMAGE"` para comprobarla.

### 4. Un contenedor puede ejecutarse, ejecutar un comando y eliminarse

Establece `IMAGE` con la imagen del destino configurado. Los comandos siguientes funcionan
tal como están escritos con la imagen de sesión predeterminada:

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
CHECK_NAME="mj-podman-check-$$"
podman run --init --detach --name "$CHECK_NAME" "$IMAGE" sleep infinity
podman exec "$CHECK_NAME" /bin/sh -c 'printf "Mjolnir Podman exec works\n"'
podman rm --force "$CHECK_NAME"
```

Resultado esperado: cada comando termina con código cero, el comando `exec` imprime `Mjolnir Podman exec
works` y `podman container exists "$CHECK_NAME"` termina con un código distinto de cero después del
comando de eliminación.

### 5. Los contenedores pueden llegar a GitHub por HTTPS

Esta comprobación independiente usa una imagen pequeña con curl, así que no supone que curl
esté presente en todas las imágenes de entorno de ejecución personalizadas:

```console
podman run --rm docker.io/curlimages/curl:8.10.1 \
  -fsSIL --max-time 15 https://github.com/ -o /dev/null
```

Resultado esperado: código de salida cero. Esto confirma el DNS, la red de los contenedores sin root,
los certificados de CA y el acceso HTTPS saliente necesario para clonar bundles de GitHub.

## Fallos habituales y soluciones exactas

### Falta `newuidmap` o `newgidmap`

Comprueba los asistentes:

```console
command -v newuidmap
command -v newgidmap
```

Si alguno de los comandos falla, instala el paquete que los proporciona, luego inicia una
sesión de inicio nueva y vuelve a ejecutar la verificación:

```console
sudo apt install -y uidmap
# or, on Fedora:
sudo dnf install -y shadow-utils
```

### No hay ninguna entrada en `/etc/subuid` o `/etc/subgid` después de crear el usuario

Crea rangos que no se solapen para el usuario de Mjolnir y luego cierra la sesión y vuelve a iniciarla:

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman system migrate
```

Si el rango de ejemplo ya está asignado, el administrador debe elegir en su lugar un
rango sin usar. No edites las asignaciones de otra cuenta.

### Podman indica el modo con root o no puede conectarse

`podman info` indica `"rootless": false` cuando Podman se ejecuta como root.
Mjolnir requiere un motor sin root.

En Linux y WSL2, ejecuta Mjolnir como el usuario normal sin `sudo`. Si hay seleccionada una conexión
remota, quítala y comprueba el motor local:

```console
unset CONTAINER_HOST CONTAINER_CONNECTION
podman info --format json
```

Mjolnir rechaza un motor `serviceIsRemote` en Linux, porque el destino local
registraría contenedores en otro host. Para otra máquina, usa en su lugar un destino Podman `ssh`.

### Las descargas o el HTTPS de GitHub fallan dentro de un contenedor

Primero distingue el DNS/TLS del host de la red de los contenedores con el comando HTTPS
de más arriba. Instala `ca-certificates` y `slirp4netns` con los comandos de la distribución si
faltan. Los proxies corporativos deben configurarse para el entorno de Podman sin root
y pasarse a los contenedores según la política de la organización;
nunca pongas credenciales del proxy en la configuración de Mjolnir que se guarda en el repositorio.

### WSL2

Usa una distribución **WSL2** actual, no WSL1. En Windows, verifica la versión
y actualiza el kernel de WSL cuando Podman indique `operation not permitted` o los espacios de nombres de
usuario no estén disponibles:

```powershell
wsl -l -v
wsl --update
wsl --shutdown
```

Luego vuelve a abrir la distribución Linux, instala Podman y `uidmap` dentro de esa
distribución, configura allí `/etc/subuid` y `/etc/subgid` y vuelve a ejecutar todos los
comandos de verificación. Mjolnir usa directamente la CLI de Podman y no requiere un
socket de la API de Podman ni un servicio de systemd, pero la red sin root sigue necesitando
la compatibilidad del kernel de WSL2 y `slirp4netns` (o la configuración de `pasta` de la distribución).
Mantén los repositorios de Mjolnir y el almacenamiento de Podman en el sistema de archivos de Linux (por ejemplo,
en `~/`), no en `/mnt/c`, para tener los permisos de Linux correctos y un rendimiento
del sistema de archivos overlay mucho mejor.
