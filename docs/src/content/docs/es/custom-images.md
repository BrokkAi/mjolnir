---
title: Imágenes de contenedor personalizadas
description: Lo que debe proporcionar una imagen de contenedor para funcionar con cualquier entorno de ejecución de contenedores local o por SSH.
sourceHash: "cef989d3a600"
---

Mjolnir usa `ghcr.io/brokkai/mjolnir/session-base:latest` para las sesiones en
contenedor de forma predeterminada. Esa imagen es la imagen de sesión
predeterminada de Mjolnir, basada en Ubuntu 24.04, con Node.js y los harness de
agente fijados ya preinstalados. Usa `mj image build` para compilar una imagen
por bundle a partir de la receta de mise del repositorio, o establece el `image`
de un destino en una imagen personalizada que cumpla el contrato siguiente. El
[modo de daemon en contenedor](/es/daemon-container/) tiene su propia imagen y
su propia configuración.

## El punto de entrada

mj inicia el contenedor de una sesión en segundo plano, con `sh -c 'trap "" ...; exec sleep infinity'`
como comando (el trap hace que las señales enviadas al proceso principal del contenedor no hagan nada), y ejecuta cada comando posterior —la subida del worker, Git, el harness
y el puente ACP— con `exec` sobre ese contenedor en ejecución. Tu imagen
necesita un shell POSIX y un binario `sleep` en el `PATH`. Aparte de eso, no
necesita ningún supervisor de procesos ni sistema de init en particular.

## Git y GitHub CLI

Si falta `git` o `gh`, Mjolnir instala ambos por sí mismo la primera vez que una
sesión los necesita, usando el que encuentre de `apt-get`, `dnf`, `yum` o `apk`,
y configura `gh auth git-credential` como el asistente de credenciales HTTPS
para `github.com` y `gist.github.com`. Esa instalación automática necesita root o
`sudo` sin contraseña dentro del contenedor, además de uno de esos gestores de paquetes.

Si tu imagen se ejecuta como un usuario que no es root y no tiene `sudo`, o usa otro
gestor de paquetes, incluye tú mismo `git` y `gh` en la imagen. En cualquier caso,
`gh` es lo que permite que funcionen los push de Git por HTTPS con el token de GitHub que Mjolnir sincroniza en
la sesión (consulta [Destinos de contenedor](/es/containers/)).

Mjolnir proporciona al harness su configuración de Git mediante un archivo de
configuración propiedad del worker, indicado por `GIT_CONFIG_GLOBAL`. Ese archivo incluye primero la
configuración global del propio usuario de la sesión, para que la configuración de la imagen y del usuario se siga aplicando, y luego
dirige los asistentes de credenciales de `github.com` y `gist.github.com` al
envoltorio de `gh` del worker. Se usa un archivo porque algunos harness eliminan
los nombres de variable con aspecto de credencial de los procesos que inician, lo que
entregaría solo una parte de una configuración equivalente mediante el entorno.

## Puentes ACP

Para cada harness, Mjolnir busca primero en el `PATH` un binario de puente
incluido en la imagen: `codex-acp`, `claude-agent-acp`, `kimi`, `grok`, `opencode` o `dsh-acp`. Si no encuentra
ninguno, el worker instala el artefacto exacto fijado por Mjolnir en una caché que reserva para su uso.
Codex, Claude Code y DSH usan `npm ci`; los demás harness usan sus artefactos
directos o paquetes fijados. Mjolnir reutiliza Node.js y npm compatibles de la
imagen, o descarga y verifica su Node.js fijado en la caché del usuario con
su propio cliente HTTPS. DSH necesita Node.js 24.9 o posterior; cuando la imagen no tiene un
entorno de ejecución compatible, Mjolnir proporciona un Node.js 24.24.0 gestionado. La instalación
de los harness no requiere `curl`, `tar` ni un instalador del proveedor basado en shell.
Codex también usa la instalación fijada cuando la versión del puente de la imagen difiere
de la fijada por Mjolnir. La selección y la instalación terminan antes de que el worker inicie
una sesión ACP.

Las versiones fijadas de Node.js para Linux son compilaciones para glibc. Una imagen musl debe proporcionar
su propio entorno de ejecución Node.js 22+ compatible o un puente incluido en la imagen; Mjolnir
informa de que falta el cargador de glibc antes de descargar un archivo inutilizable.

Un `opencode` incluido en la imagen debe ser OpenCode 2, porque cada sesión importa sus
inicios de sesión con `opencode auth import` antes de iniciarse.

La imagen de sesión predeterminada de Mjolnir incluye `@brokkai/dsh-acp@0.8.4`. En una imagen
personalizada, Mjolnir reutiliza un `dsh-acp` compatible del `PATH` cuando está disponible;
si no, instala el paquete de npm fijado en su caché de harness gestionada.
El paquete incluye los binarios de la versión y el entorno de ejecución de DSH fijado, y necesita
Node.js 24.9 o posterior. Mjolnir proporciona un Node.js 24.24.0 gestionado cuando la imagen
no tiene un entorno de ejecución compatible. Linux necesita glibc 2.34 o posterior, así que las imágenes musl
como Alpine no pueden ejecutar DSH.

Incluir los puentes en una imagen personalizada evita ese coste de instalación.
Las imágenes de Codex deberían instalar la versión del puente fijada por
Mjolnir y establecer `CODEX_PATH` en el ejecutable de Codex instalado para que el puente
ejecute el proveedor seleccionado.

Los comandos del worker y de los puentes propios de Mjolnir se inician con el entorno que
descubrió el worker, no bajo un shell de inicio de sesión propio. Por tanto, las imágenes deben
exponer las herramientas necesarias en el `PATH` normal de los procesos; una configuración del PATH que existe
solo en un archivo de configuración oculto del usuario solo es visible si el propio shell del usuario de la imagen lo lee
durante la sonda de inicio del worker. La interfaz `!command` documentada siempre ejecuta
el comando mediante `bash -lc`, así que una imagen personalizada también debe proporcionar `bash` en el
`PATH` para que esa interfaz funcione. Esos comandos usan intencionadamente el entorno de shell
del usuario de la sesión.

Mjolnir puede instalar Muse Code y su adaptador ACP bajo demanda. Para incluirlos
en una imagen personalizada, coloca `muse-acp` en el `PATH` y establece `MUSE_CLI` en la
ruta absoluta del ejecutable nativo `muse`. El archivo
`go/internal/harnessinstall/assets/muse/runtime.json` del instalador gestionado indica la versión fijada
del binario nativo y sus sumas de comprobación por plataforma.

## Herramientas del proyecto

Después del clon, el worker instala también en tu imagen la receta de mise de cada repositorio (consulta
[Entornos de proyecto](/es/project-environments/)). Usa un
`mise` del `PATH` de la imagen si lo hay; si no, descarga el mise estático
fijado de Mjolnir, que funciona igual en imágenes glibc y musl. Las imágenes que
definen `MISE_DATA_DIR`, `RUSTUP_HOME` o `CARGO_HOME` conservan sus valores, así que se reutilizan las
herramientas que preinstalaste con mise. Los repositorios sin receta dejan
intacto el entorno de tu imagen. `[bootstrap.packages]` necesita root o
`sudo` sin contraseña y un gestor de paquetes compatible con mise.

También puedes fijar herramientas en una configuración global de mise. Una sesión usa
el directorio `mise` bajo el `XDG_CONFIG_HOME` de la cuenta de inicio de sesión, o
`~/.config/mise` si no está definido (`/root/.config/mise` en una sesión de Podman).
Cada harness y cada comando que ejecuta reciben ese directorio como `MISE_CONFIG_DIR`,
incluso cuando un harness tiene su propio `XDG_CONFIG_HOME` preparado. Para elegir otra
configuración, define `MISE_CONFIG_DIR` o `MISE_GLOBAL_CONFIG_FILE` en la imagen o en el
entorno del destino.

Si `MISE_DATA_DIR` no está definido, las herramientas que una sesión encuentra o instala
con mise viven en `/opt/mise` cuando un repositorio tiene una receta y, en caso contrario,
en el directorio de mise propio de la cuenta de inicio de sesión, normalmente
`~/.local/share/mise`. Es igual para todos los harness. Al iniciar un contenedor, Mjolnir
crea `/opt/mise`, propiedad del usuario configurado del contenedor, si no existe. Un
`/opt/mise` existente se deja tal cual.

Mjolnir inicia sus propios puentes basados en Node con el Node que resolvió para ellos,
no con el primer `node` que aparezca en el `PATH`, así que un proyecto que fija un
Node más antiguo no afecta al harness.

## El espacio de trabajo y los archivos propios de Mjolnir

Las sesiones trabajan bajo `/workspace`. Por separado, Mjolnir escribe su propio binario
de relay de la sesión y una copia preparada y filtrada por lista de permitidos del perfil del harness
(credenciales, configuración, skills y similares) bajo `/var/lib/hel/` dentro del
contenedor; por ejemplo, `/var/lib/hel/workers/<session-id>` y
`/var/lib/hel/profiles/<session-id>`.

Los nuevos contenedores de sesión de Podman se ejecutan con uid y gid `0:0` en el espacio de nombres de
usuario rootless predeterminado. El uid 0 del contenedor se asigna a la cuenta del host que ejecuta Mjolnir.
De forma predeterminada, el contenedor usa el directorio personal de la cuenta root, `/root`, salvo que la
imagen o el entorno del destino establezcan otro. Los perfiles de los harness
siguen preparados bajo `/var/lib/hel/profiles/<session>`. Los workers y perfiles subidos
pasan a ser propiedad del usuario configurado del contenedor antes de que se restrinjan
sus permisos. Docker y Apple container conservan el usuario y el `HOME` de la imagen. En
esos motores, ese usuario necesita acceso de escritura a `/workspace` y `/var/lib/hel`.

Las imágenes necesitan `chown` y `stat -c '%u:%g'` (tanto GNU coreutils como BusyBox
los proporcionan). La imagen de referencia crea `/workspace` y `/var/lib/hel`
antes de cambiar a su usuario `hel`; la asignación del uid 0 de Podman rootless hace que estos
directorios sean escribibles para las sesiones de Podman sin cambiar los propietarios
de las capas de la imagen.

## Pruebas de navegador y herramientas de perfilado

Nada en el contrato del contenedor requiere ninguna de las dos cosas, pero la imagen de referencia incluye
ambas para que estén disponibles de forma constante. Esto evita depender de la instalación de paquetes
en tiempo de ejecución, que puede no estar disponible con el usuario de imagen configurado de Docker o
Apple container.

El Chromium de Playwright necesita un conjunto de bibliotecas compartidas de X11, GTK y fuentes que
la mayoría de las imágenes base omiten. La imagen de referencia las instala con
`npx playwright@<version> install-deps chromium`, fijado a la misma versión de Playwright
que usa `tests/e2e/web/package.json`, y preinstala el shell headless de Chromium
en `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright` para que una ejecución de pruebas
no necesite red. Solo se incluye el shell, que es lo que inicia una configuración con `headless: true`;
agrega tú mismo `npx playwright install chromium` si necesitas
Chromium con interfaz gráfica. Si tu imagen omite todo esto, ejecuta
`npx playwright install --with-deps chromium` dentro de la sesión antes de las pruebas
de navegador, lo que necesita root o `sudo` sin contraseña.

Para el análisis opcional de cobertura local, la imagen de referencia incluye el
componente de rustup `llvm-tools-preview`, `cargo-llvm-cov` fijado y `lcov`, para que
`genhtml` pueda renderizar la salida de lcov.

La imagen de referencia también incluye `perf` (el `linux-perf` de Debian),
`cargo-flamegraph`, `samply` y `heaptrack`. `perf` depende del
kernel del host y de la política del entorno de ejecución, además de la imagen: necesita
`kernel.perf_event_paranoid` con un valor de 1 o inferior en el host, o un entorno
que ya proporcione la capacidad necesaria. Mjolnir no tiene ninguna clave de
configuración para agregar capacidades al contenedor ni argumentos arbitrarios al entorno de ejecución.

## Métricas de recursos

mj muestrea `/sys/fs/cgroup` (`memory.current`, `memory.max`,
`memory.swap.current`, `memory.swap.max`, `cpu.stat`, `cpu.max`) dentro del
contenedor para alimentar las cifras de CPU y memoria del panel de recursos. Esto
necesita cgroup v2. Si esos archivos no se pueden leer, el comando de muestreo
falla, y Mjolnir descarta silenciosamente esa muestra fallida en lugar de generar un
error: la sesión sigue funcionando con normalidad, pero el panel de recursos no mostrará
cifras actuales para ella. Nada de la ejecución del contenedor ni de la propia sesión
depende de que cgroup v2 esté presente.

## Lo que no puedes anular

La configuración de la plantilla de contenedor expone exactamente siete claves: `image`,
`platform`, `cpus`, `memory`, `environment`, `pull_policy` y
`workspace_storage`. La política de descarga de imágenes se aplica a los destinos de Podman, Docker y Apple container.
Los tres participan en las descargas de imágenes en segundo plano y en los
refrescos aptos de etiquetas móviles, incluidos los destinos de Podman y Docker por SSH; el inicio también
evalúa la política configurada. El almacenamiento del espacio de trabajo no predeterminado
es exclusivo de Podman; los destinos de Docker y Apple lo rechazan.
No hay ninguna clave de configuración
para argumentos adicionales arbitrarios del entorno de ejecución de contenedores. Mjolnir deriva por sí mismo el
resto del comando de ejecución —el nombre de contenedor generado y las
etiquetas de propiedad `dev.mj.session`, `dev.mj.managed` y `dev.mj.instance` que usa
para encontrar y recuperar más tarde sus propios contenedores— y valida que nada pueda anularlas
antes de iniciar un contenedor.

## Destino de ejemplo

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
# Selects the image platform and the matching mj worker architecture.
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.podman.environment]
# Extra container environment variables, merged in at container start.
RUSTFLAGS = "-D warnings"
```

Usa `kind = "docker"` bajo una tabla `[targets.docker]` para aplicar el mismo contrato
de imagen en Docker.
