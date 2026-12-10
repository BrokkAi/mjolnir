---
title: Ejecutar el daemon en un contenedor
description: Ejecutar el daemon de Mjolnir como una instancia autónoma de Docker o Podman con su propio volumen de datos.
sourceHash: "74097b8d8089"
---

Mjolnir ejecuta su daemon en el host de forma predeterminada. Establecer
`[daemon] runtime` en `docker` o `podman` es una opción que se activa
expresamente y que traslada todo el daemon a un único contenedor de larga
duración.

El contenedor es su propia máquina. Tiene una red y un espacio de nombres de PID
privados, su propio sistema de archivos y un único volumen de datos con nombre
montado en `/var/lib/mjolnir`. No monta tu directorio personal, las copias de
trabajo de tus proyectos ni los directorios de datos del host, salvo que los
pidas en `[daemon] mounts`. Todo lo que pertenece a Mjolnir —la base de datos de
sesiones, la configuración, los directorios personales de los harness, las
cachés, los puntos de control y el índice del historial— vive en ese volumen.

## Activarlo

```toml
[daemon]
runtime = "docker"          # or "podman"; "host" is the default
# image = "ghcr.io/brokkai/mjolnir/daemon:latest" # optional override
# mounts = ["/srv/projects"]  # optional host directories
```

Luego ejecuta cualquier comando:

```console
mj sessions
```

El primer inicio descarga `ghcr.io/brokkai/mjolnir/daemon`, crea el volumen con
nombre y el contenedor, e inicia `mj daemon-run` dentro de él. Las versiones
publicadas usan la etiqueta de su versión y las compilaciones de desarrollo usan
`:latest`. Los inicios posteriores reutilizan el mismo contenedor y el mismo
volumen. `mj daemon status` informa del nombre del contenedor.

Esta imagen predeterminada es distinta de
`ghcr.io/brokkai/mjolnir/session-base:latest`, la imagen de sesión
predeterminada de Mjolnir basada en Ubuntu 24.04, con Node.js y los harness de
agente fijados ya instalados. Cambiar la imagen de un destino de sesión no
cambia la imagen del daemon.

La imagen contiene el daemon y el worker de sesión. Las sesiones cuyo destino es
`localhost` ejecutan su worker dentro del contenedor del daemon. Mjolnir prepara
bajo demanda los harness fijados y Node.js para las sesiones, el descubrimiento
de modelos, `mj login` y las comprobaciones de cuota. Las instalaciones de los
harness y los inicios de sesión persisten en el volumen.

La imagen se construye a partir de `containers/Containerfile.daemon`. Para
construirla desde una copia de trabajo de Git, ejecuta
`scripts/build-daemon-image.sh podman` (o pasa `docker`) y establece
`[daemon] image` en `localhost/mjolnir/daemon:dev`.

## Datos y reinicios

El volumen es la parte duradera. Detener el daemon, reemplazar su compilación o
volver a iniciarlo no hace perder el almacén ni la configuración. Eliminar el
contenedor mientras se conserva su volumen también es seguro; el siguiente
inicio crea un contenedor nuevo y monta el mismo volumen.

`mj daemon stop` pide al daemon que se detenga. Si no responde, Mjolnir detiene
el contenedor a través del motor. Una detención forzada también detiene los
workers que se ejecutan en ese contenedor.

## Configuración inicial e inicios de sesión

Inicia `mj` sobre un volumen nuevo y espera a que el cuadro de diálogo de
bienvenida termine de detectar los agentes. La configuración del primer inicio
prepara los harness en el contenedor del daemon y configura el volumen. Usa
`mj login` para iniciar sesión.

```console
mj login --profile codex
```

Cuando la ubicación en contenedor está activada, `mj login` y las comprobaciones
de requisitos previos de `mj doctor` se ejecutan dentro del contenedor del
daemon, con los directorios personal, de datos y de configuración apuntando al
volumen.

## Directorios del host

De forma predeterminada, el contenedor no tiene archivos del host. Para que una
sesión pueda editar un directorio del host, indícalo explícitamente:

```toml
[daemon]
runtime = "docker"
mounts = ["/srv/projects"]
```

El directorio aparece en la misma ruta absoluta dentro del contenedor. Es un
montaje bind normal: los cambios que hace el agente son cambios en el host.
Nada más del host es visible.

## Volver al host

`host` y `docker`/`podman` son ubicaciones distintas con directorios de datos
distintos. No es necesario volver al host para el uso normal. Si lo haces,
considera el volumen como la fuente de verdad y copia o exporta lo que
necesites antes de iniciar un daemon en el host; los dos almacenes no se
fusionan automáticamente.

## Requisitos

- Docker con un daemon de Linux accesible, incluido Docker Desktop en macOS o
  Windows.
- O Podman sin root en Linux.
- El motor de contenedores debe poder descargar imágenes de `ghcr.io`.
