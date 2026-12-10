---
title: Destinos de Apple container
description: Instalar y verificar el entorno de ejecución de contenedores de Apple para sesiones desechables de Mjolnir en Apple silicon.
sourceHash: "8dc266986b9e"
---

Un entorno de ejecución `apple-container` ejecuta cada sesión en un contenedor
Linux independiente a través de la CLI `container` de Apple. Solo está
disponible en Apple silicon con macOS 26 o posterior y, como todo destino
aislado, ejecuta el harness seleccionado en su modo sin restricciones.

## Instalar el entorno de ejecución

Instala el paquete oficial firmado de Apple siguiendo las
[instrucciones de instalación del proyecto container](https://github.com/apple/container#initial-install).
Mjolnir no lo descarga ni lo instala por ti.

Mjolnir inicia el servicio cuando una sesión lo necesita. Si encuentra el
servicio detenido, ejecuta `container system start --enable-kernel-install`,
que instala el kernel predeterminado si hace falta. El daemon de Mjolnir
también inicia el servicio local en segundo plano al arrancar cuando hay
configurado un destino local de Apple container.

En un Mac con Intel o con una versión anterior de macOS, usa en su lugar un
[destino SSH remoto](/es/ssh/) o un [destino EC2](/es/aws/).

## Configurar un destino

Mjolnir proporciona este destino local automáticamente en macOS y comprueba el
entorno de ejecución antes de permitir que se seleccione. Personalízalo en
**prefix+s Configuración → Entornos de ejecución**:

```toml
[targets.apple-container]
kind = "apple-container"
```

El destino acepta los campos comunes de los contenedores:

| Clave | Obligatoria | Significado |
| --- | --- | --- |
| `image` | no | Imagen Linux usada para cada nueva sesión; el valor predeterminado es `ghcr.io/brokkai/mjolnir/session-base:latest`, la imagen de sesión predeterminada de Mjolnir basada en Ubuntu 24.04, con Node.js y los harness de agentes fijados preinstalados. |
| `pull_policy` | no | `auto` (predeterminado), `always`, `newer`, `missing` o `never`. |
| `platform` | no | Plataforma explícita de la imagen cuando la selección del entorno de ejecución la necesita. |
| `cpus` | no | CPU de reserva del backend cuando un lanzamiento por la API omite una asignación por sesión. |
| `memory` | no | Memoria de reserva del backend cuando un lanzamiento por la API omite una asignación por sesión. |
| `environment` | no | Variables de entorno agregadas dentro del contenedor. |

Apple container no acepta la sustitución `workspace_storage` de Podman. Cada
sesión obtiene un espacio de trabajo aislado gestionado por el entorno de
ejecución.

El asistente de nueva sesión de la TUI no usa `cpus` ni `memory` como selección
inicial. Empieza con la asignación recordada para el Mac, o con la base de
4 CPU/8 GiB cuando no se ha recordado ninguna. Seleccionar **Guardar como tamaño
predeterminado** guarda el valor predeterminado elegido para ese host. La
asignación por sesión seleccionada tiene prioridad sobre estos valores de
reserva del backend definidos en el destino.

Mjolnir calcula el presupuesto de los contenedores de Apple frente a la CPU y la
RAM físicas del Mac, no frente a cada VM por separado. Reserva una quinta parte
de la RAM física para macOS y suma los límites configurados de todos los
contenedores que le pertenecen. La interfaz informa de la RAM restante
garantizada: la compresión de memoria y las páginas recuperables no cuentan como
capacidad adicional. Se rechaza un lanzamiento que superaría ese presupuesto de
RAM, incluida una reanudación o un traslado a un destino de Apple container. Las
VM de Apple no devuelven a macOS la memoria liberada. La sobreasignación de CPU
produce una advertencia y el lanzamiento continúa. Docker y Podman en el mismo
Mac también permiten la sobreasignación de RAM con una advertencia. Mjolnir
nunca detiene una sesión automáticamente para hacer sitio.

Apple container participa en la descarga de imágenes en segundo plano del
daemon, igual que Podman y Docker: una imagen configurada que el host no tiene
se descarga unos segundos después de que arranque el daemon, y una etiqueta
móvil elegible se actualiza cada hora, con `container image inspect` y
`container image pull`. También evalúa `pull_policy` al aprovisionar cada
sesión, de modo que una actualización elegible de la imagen sigue ocurriendo
como parte del lanzamiento.

## Ejecutarlo en otro Mac

El entorno de ejecución puede estar en una máquina SSH, lo que permite a un
controlador Linux —o a un Mac con Intel— usar el Mac con Apple silicon que tiene
al lado:

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Instala el entorno de ejecución en el Mac remoto siguiendo las [instrucciones de
instalación](https://github.com/apple/container#initial-install). Mjolnir
inicia el servicio en el Mac remoto cuando una sesión lo necesita y ejecuta
`container` con el `PATH` del sistema del Mac, que incluye `/usr/local/bin`.
Comprueba la configuración antes de agregar la máquina:

```console
ssh mac.example.com /usr/local/bin/container --version
ssh mac.example.com /usr/local/bin/container system status --format json
```

Cuando guardas esa máquina, Mjolnir la sondea por SSH: `uname -sm`,
`sw_vers -productVersion`, `container --version` y
`container system status --format json`. Tanto los servicios en ejecución como
los detenidos son elegibles en **Configuración → Entornos de ejecución**.
`mj doctor` la comprueba de la misma forma. Todos los comandos de la sesión se
ejecutan en ese Mac; el controlador necesita `ssh`, pero ningún entorno de
ejecución de contenedores local. El Mac y su servicio de contenedores siguen en
ejecución cuando las sesiones se detienen.

## Verificarlo de extremo a extremo

Ejecuta las comprobaciones estáticas y luego activa expresamente la prueba de
humo desechable:

```console
mj doctor --json
mj doctor --json --smoke
```

La prueba de humo usa la imagen configurada del destino, crea un contenedor
desechable, ejecuta `true` y lo elimina. Si no existe ningún entorno de
ejecución `apple-container`, doctor usa una imagen estándar pequeña. La prueba
de humo inicia un servicio detenido.

Al lanzar la sesión, Mjolnir comprueba el servicio, prepara la imagen, crea
el contenedor etiquetado, instala o detecta Git y el puente ACP seleccionado,
y clona el [bundle](/es/workspaces-bundles/) configurado en `/workspace`.
Se aplican las mismas reglas de [punto de control verificado y reanudación en
un destino nuevo](/es/durability/) que en los demás destinos aislados.

Consulta [Destinos de contenedor](/es/containers/) para la actualización de
imágenes, la caché de clones, los directorios adjuntos, las credenciales y el
comportamiento de recuperación comunes a todos los entornos de ejecución de
contenedores. Consulta [Imágenes personalizadas](/es/custom-images/) antes de
reemplazar la imagen de agente de referencia.
