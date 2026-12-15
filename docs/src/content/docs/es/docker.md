---
title: "Docker para Mjolnir"
description: "Configuración de Docker, directorios adjuntos con OverlayFS, ciclo de vida y verificación para los destinos de contenedor de Mjolnir."
sourceHash: "09324e29ece5"
---

Este es el contrato operativo para los hosts que ejecutan destinos Docker de Mjolnir.
Mjolnir maneja la CLI de Docker y necesita que esta llegue a un daemon de Docker para Linux.
Para Docker en esta máquina, los directorios de origen adjuntos deben ser visibles dentro del
sistema de archivos del daemon de Docker. En Linux con un daemon nativo, los directorios adjuntos de copia en escritura
usan OverlayFS, y el almacenamiento con escritura vive en volúmenes gestionados por
Docker. En macOS, todos los daemons de Docker (Docker Desktop, Colima, OrbStack) se ejecutan
en una VM Linux que accede a los directorios del host mediante una carpeta compartida, como también hace Docker
Desktop en Linux. Una carpeta compartida no puede servir de base a un overlay, así que en estos
daemons los directorios adjuntos de copia en escritura se montan en solo lectura, y Mjolnir informa de cada uno
cuando se inicia la sesión. El directorio debe seguir compartido con la VM. Para Docker en una máquina SSH, los orígenes adjuntos
están en el host SSH configurado. El controlador usa la CLI de Docker y no
instala Docker localmente para un destino SSH.

## Configurar un destino

```toml
[targets.docker]
kind = "docker"
```

Un destino Docker por SSH usa la configuración existente de OpenSSH y ejecuta las operaciones
de sistema de archivos de Docker en el host remoto:

```toml
[machines.builder]
kind = "ssh"
host = "builder"

[targets.builder-docker]
kind = "docker"
machine = "builder"
```

El valor `host` es una dirección SSH (normalmente un alias de
`~/.ssh/config`). Debe admitir `ssh builder true` de forma no interactiva; configura
las claves y la verificación del host antes de ejecutar `mj doctor`. El usuario remoto debe
poder ejecutar Docker, y Docker Engine debe estar instalado y en ejecución allí.
Mjolnir no reenvía un socket de Docker, no crea un contexto de Docker ni instala
Docker en la máquina controladora.

Antes del inicio, Mjolnir ejecuta:

```console
docker info --format '{{json .}}'
```

El comando debe tener éxito e indicar `linux` como sistema operativo del servidor.
Cuando Docker sin root indica que no puede aplicar un límite de CPU o de memoria
solicitado, Mjolnir descarta ese límite y muestra cómo configurar la delegación de cgroups.
Para cada sesión, Mjolnir inicia un contenedor desacoplado y etiquetado, usa `docker exec`
y `docker cp` para el worker y sus archivos, y elimina exactamente ese contenedor
solo después de que el punto de control tenga éxito.

Cada sesión también monta en `/tmp` un volumen de Docker privado respaldado en disco, con
el modo 1777 para que los usuarios de la imagen que no son root puedan crear archivos temporales. Las escrituras temporales
van directamente al sistema de archivos del host del daemon y no a la capa
overlay con escritura del contenedor. Este volumen se excluye de los puntos de control y se elimina después
del contenedor, así que su contenido se pierde cuando se destruye el entorno de la sesión. Un
directorio adjunto explícito en `/tmp` conserva el comportamiento configurado.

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
No hay ninguna alternativa destructiva.

Previsualiza y pon en cola desde la CLI:

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

El valor predeterminado `pull_policy = "auto"` lanza con `docker run --pull=missing`, así que
una sesión empieza a partir de la imagen en caché. En su lugar, el daemon mantiene al día las imágenes
remotas `:latest`: una vez por hora ejecuta `docker pull` y luego
`docker image prune -f` para cada una de esas imágenes. Las etiquetas con versión, los nombres locales y
las referencias fijadas por digest se quedan en caché. Docker no tiene la forma `--pull=newer`, así que
Mjolnir asigna un `newer` y un `always` explícitos a `docker run --pull=always`:
Docker comprueba el digest del manifiesto en el registro y reutiliza las capas sin cambios.
`missing` y `never` se corresponden directamente con las políticas de ejecución equivalentes de Docker.

## Windows nativo

En Windows nativo, Docker Desktop ejecuta su motor Linux en una máquina virtual.
El destino `docker` integrado funciona con él, sin máquina SSH ni distribución
de Linux propia.

1. Instala [Docker Desktop](https://www.docker.com/products/docker-desktop/) e
   inícialo en el modo de contenedores de Linux.
2. Ejecuta `mj doctor` y luego `mj doctor --smoke`. El segundo comando ejecuta un
   contenedor de prueba y le adjunta un directorio de prueba de solo lectura.

Docker Desktop accede a las carpetas de Windows mediante una carpeta compartida, que
no puede servir de base a un overlay de copia en escritura, así que cada directorio
adjunto se monta en solo lectura (consulta más abajo). Mjolnir ejecuta Docker desde
Windows PowerShell y no necesita `sh`.

## Directorios adjuntos con escritura

Mjolnir mantiene el mismo comportamiento de los directorios adjuntos en Docker y en Podman. Un
directorio adjunto con escritura lee el directorio del host seleccionado, pero escribe en
los directorios upper y work de OverlayFS que pertenecen a la sesión, sin cambiar el directorio original del host.
Los directorios adjuntos de solo lectura siguen siendo montajes bind de solo lectura
normales.

Para cada directorio adjunto con escritura, Mjolnir crea un volumen local de Docker etiquetado de
esta forma:

```console
docker volume create --driver local \
  --label dev.mj.managed=true \
  --label dev.mj.session=<session-id> \
  --opt type=overlay \
  --opt device=overlay \
  --opt o=lowerdir=<source>,upperdir=<upper>,workdir=<work> \
  <volume-name>
```

El controlador de volúmenes local integrado de Docker pasa estas opciones a la operación de montaje
de Linux. Los directorios upper y work viven en un volumen de respaldo de Docker independiente
y etiquetado, en el sistema de archivos Linux del daemon. Un contenedor auxiliar de corta duración que usa la
imagen configurada crea estos directorios; no requiere el modo privilegiado. El origen
sigue siendo el directorio compartido del host: Mjolnir no lo copia en el volumen.
Mjolnir verifica las etiquetas de propiedad antes de reutilizar o eliminar recursos y
rechaza los volúmenes o contenedores auxiliares ajenos que colisionan. La capa con escritura
conserva la propiedad y los permisos del directorio de origen. Igual que con los montajes
de Docker normales, los archivos de los directorios adjuntos deben permitir el acceso al usuario configurado de la imagen;
Mjolnir no reescribe la propiedad de los archivos ni ejecuta la sesión como root.

Si un inicio falla, Mjolnir elimina solo los recursos que llevan la identidad de sesión
esperada. Al suspender o destruir, elimina primero el contenedor, luego sus volúmenes
etiquetados y luego el volumen de respaldo. Conserva el volumen de respaldo si
no se pudo eliminar el contenedor o algún volumen, para evitar borrar datos bajo un
montaje activo.

OverlayFS requiere un daemon Linux con montajes overlay que funcionen. Sus directorios upper y
work deben estar en el mismo sistema de archivos compatible. Mjolnir cambia automáticamente
a solo lectura los orígenes de directorios adjuntos que se sabe que son incompatibles, como NFS, SMB, FUSE, FAT
u otro OverlayFS, e informa de ese cambio durante el inicio.

## Verificar Docker y la imagen

Los destinos de sesión usan de forma predeterminada `ghcr.io/brokkai/mjolnir/session-base:latest`,
la imagen de sesión predeterminada de Mjolnir basada en Ubuntu 24.04, con Node.js y los
harness de agentes fijados y preinstalados. Usa
`mj image build` para compilar una imagen por bundle a partir de la receta de mise del proyecto.
El modo de daemon en contenedor usa `ghcr.io/brokkai/mjolnir/daemon`.

Para un destino local, asegúrate de que la CLI puede llegar al daemon y descargar la imagen
del destino. Los ejemplos usan la imagen de sesión predeterminada:

```console
docker info
docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Para un destino SSH, ejecuta las comprobaciones equivalentes en el host configurado:

```console
ssh builder docker info
ssh builder docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Luego ejecuta las comprobaciones de Mjolnir:

```console
mj doctor --json
mj doctor --json --smoke
```

La comprobación normal verifica el daemon y cada imagen configurada. La prueba
de humo crea su directorio de origen temporal bajo el directorio personal compartido del usuario en
macOS, o en el directorio temporal del host en Linux. Con un daemon Linux nativo
adjunta el directorio a través de la vía OverlayFS gestionada, escribe a través de
la vista del contenedor, confirma que el directorio de origen no cambió y
elimina el contenedor, el volumen overlay y el volumen de respaldo. Con un daemon
alojado en una VM, adjunta el directorio en solo lectura, como hacen allí las sesiones, y confirma
que el contenedor puede leerlo pero no escribir en él. Una prueba de humo fallida es
`fixable`, así que `mj doctor --smoke` termina con un código distinto de cero. Los directorios de origen fuera de
las ubicaciones compartidas de la VM deben compartirse en la configuración de Docker Desktop o de Colima
antes de poder adjuntarlos. Resuelve todos los resultados `fixable` antes de lanzar una sesión.

## Caché de clones de Git y recuperación

Los destinos Docker usan la misma caché de clones de Git del host que los destinos Podman locales. Para
Docker en una máquina SSH, esta caché está en el host SSH. Mjolnir monta en solo lectura una instantánea
de la sesión, deja que el clon dentro del contenedor tome prestados sus objetos y recurre a un
clon normal por la red si falla la preparación de la caché. Las instantáneas de sesión se eliminan
después del contenedor al que pertenecen.

Si Mjolnir sale mientras un contenedor sobrevive, `mj recover scan` encuentra los contenedores
de Docker que llevan etiquetas de propiedad de Mjolnir, incluso en un host Docker por SSH.
De forma predeterminada, el análisis incluye solo los contenedores marcados con la identidad
`dev.mj.instance` de la instancia actual de Mjolnir. Usa `--all-instances` para incluir
otras instancias y los contenedores más antiguos sin marcar. La adopción verifica la propiedad
y el acceso de la instancia, inicia un contenedor detenido cuando es seguro y
vuelve a conectar su worker. Un punto de control y una reanudación normales, en cambio, aprovisionan un contenedor
de Docker nuevo a partir del archivo de recuperación verificado en el mismo host.
Si el espacio de trabajo original del worker no está en la base de datos del controlador,
la adopción agrupa la sesión en un espacio de trabajo `Recovered`. Un controlador nuevo solo puede
reconstruir la transcripción mientras el worker conserva su historial de eventos completo.
Después de que un punto de control verificado permita podar los eventos antiguos, la recuperación también
requiere ese archivo de punto de control; conserva los datos originales del controlador o importa
su punto de control en lugar de adoptar en una base de datos vacía.
