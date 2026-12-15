---
title: Instalar Mjolnir
description: Instalar el controlador de Mjolnir 2 y sus workers incluidos en Linux, macOS, WSL2 o Windows nativo.
sourceHash: "e0ded980c920"
---

El controlador de Mjolnir se ejecuta en Linux y macOS. En Windows, usa una distribución de Linux en WSL2; también se publica una compilación nativa para Windows como versión preliminar (consulta [Windows nativo](#windows-nativo-versión-preliminar)).

El instalador de versiones es la vía más sencilla. El paquete de npm y la fórmula de Homebrew instalan el mismo conjunto de binarios de la versión. Mjolnir está escrito en Go, y una versión es una compilación de él para cada plataforma; para trabajar en el propio Mjolnir, consulta [Compilar desde el código fuente](#compilar-desde-el-código-fuente). Si tu `mj` es la versión 3.1.0 o anterior, consulta [Pasar desde una versión de Rust](#pasar-desde-una-versión-de-rust).

## Instalador de versiones

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash
```

El instalador selecciona la versión para la arquitectura actual de Linux o macOS, verifica los artefactos descargados con sus archivos de suma de comprobación publicados (rechaza una versión que no los tenga) y los instala en `~/.local/bin` de forma predeterminada. El conjunto de binarios de una versión contiene:

- `mj`, el controlador de terminal y la CLI
- `mj-voice-worker`, que se usa para el dictado local
- workers de sesión estáticos de Linux para x86_64 y ARM64, para los destinos remotos y de contenedor
- en macOS, un `mj-worker` nativo para las sesiones bare locales

En Linux, `mj` y `mj-voice-worker` cargan la glibc del sistema mediante el
cargador GNU estándar; solo los workers de sesión son binarios estáticos. Alpine y
otras distribuciones basadas en musl no son plataformas para las que se publique el controlador.

Instala Git 2.39.5 o posterior en el controlador. Mjolnir usa Git en el host
y en los destinos SSH; `mj doctor` comprueba la versión local de Git y los destinos
SSH bare configurados. Las versiones anteriores no pueden revisar el trabajo fusionado antes de hacer push.

Si `~/.local/bin` aún no está en el `PATH`, el instalador ofrece actualizar el perfil de shell detectado. Abre un shell nuevo antes de ejecutar `mj`, o agrega tú mismo el directorio al `PATH`. La última línea del instalador te indica que ejecutes `mj`; consulta [Primer inicio](#primer-inicio).

Fija una versión o elige otra ubicación con variables de entorno:

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_VERSION=vX.Y.Z bash
```

Sustituye `vX.Y.Z` por la etiqueta de la versión que quieras instalar.

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_INSTALL_DIR="$HOME/bin" bash
```

`MJOLNIR_INSTALL_DIR` tiene prioridad sobre la variable compatible `INSTALL_DIR`. El script también acepta `MJOLNIR_GITHUB_OWNER` para otro propietario de las versiones, `GITHUB_TOKEN` para solicitudes autenticadas a la API de GitHub y `PROFILE` para seleccionar el perfil de shell que puede actualizar.

Vuelve a ejecutar el instalador para actualizar o reparar una instalación. Su caché de sumas de comprobación evita volver a descargar un archivo que no ha cambiado.

## Pasar desde una versión de Rust

Las versiones hasta la v3.1.0 se compilaron a partir del código fuente original de Mjolnir en Rust. Todas las versiones posteriores son la compilación de Go: el mismo `mj`, el mismo daemon y los mismos workers, que leen la misma configuración y los mismos datos, publicados con los mismos nombres de archivo y de paquete para Linux, macOS y Windows.

Un `mj` de Rust instalado no necesita que hagas nada. Su comprobación de actualizaciones habitual (consulta [Mantener Mjolnir actualizado](#mantener-mjolnir-actualizado)) encuentra la siguiente versión y pregunta `Upgrade now? [Y/n]` como con cualquier otra versión; responder `y` instala la compilación de Go en el mismo lugar y se reinicia con ella. Esto vale por igual para las instalaciones con el instalador de versiones, con npm y con Homebrew. El nuevo `mj` reemplaza el daemon en ejecución, las sesiones siguen ejecutándose y el worker de cada sesión pasa a la nueva compilación en cuanto la sesión está inactiva.

**El paso es de un solo sentido.** La compilación de Go actualiza el almacén cuando su daemon lo abre por primera vez, y después un `mj` de Rust no puede abrir ese almacén. Uno que se lo encuentre, ya sea porque quedó abierto en otro terminal o porque se volvió a instalar encima, lo rechaza (`Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188`) y termina; el daemon de Go y sus sesiones siguen en ejecución. Haz una copia de seguridad del directorio de datos antes de actualizar si es posible que quieras volver a una versión de Rust.

Dos cosas que existían para la compilación de Rust ya no están:

- **Cargo ya no es un canal de instalación.** No se publica ninguna versión más en crates.io, así que un `mj` instalado con Cargo se queda en su última versión y nunca se le ofrece una actualización. Instala con el instalador de versiones, npm o Homebrew en su lugar, y elimina los antiguos `mj`, `mj-worker` y `mj-voice-worker` del directorio de binarios de Cargo (normalmente `~/.cargo/bin`) para que no oculten los nuevos en el `PATH`.
- **No hay elección de compilación.** La v3.1.0 ofrecía la compilación de Go para Linux junto a la de Rust, elegida con **Configuración → Avanzado → Implementación** (`advanced.implementation` en `config.toml`) o con `MJOLNIR_IMPLEMENTATION=go` para el instalador. Ambas cosas han desaparecido: la opción ya no aparece, y un valor que quede en `config.toml` o en una línea de comandos del instalador se ignora. Una instalación de Go de la v3.1.0 se actualiza como cualquier otra.

En el modo de daemon en contenedor (`daemon.runtime = "podman"` o `"docker"`), el daemon ejecuta la imagen de contenedor de la versión, que es la compilación de Go de la misma versión que el `mj` que lo inicia.

## Windows nativo (versión preliminar)

Cada versión publica también `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`,
con `mj.exe`, `mj-voice-worker.exe` y los mismos workers de sesión estáticos de
Linux para x86_64 y ARM64. La compilación x64 también se ejecuta en Windows on ARM mediante emulación.
Instálala desde PowerShell:

```powershell
irm https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.ps1 | iex
```

El instalador requiere el archivo SHA-256 adjunto de la versión e instala en
`%LOCALAPPDATA%\Programs\Mjolnir\bin` para el usuario actual, y agrega esa ruta al
`Path` del usuario salvo que `MJOLNIR_NO_MODIFY_PATH` esté definida. `MJOLNIR_INSTALL_DIR` y
`MJOLNIR_VERSION` funcionan igual que con `install.sh`. Volver a ejecutarlo reemplaza los
archivos instalados, incluido un `mj.exe` en ejecución.

El conjunto de binarios de la versión preliminar solo incluye workers de sesión de Linux, así que las sesiones se ejecutan en
destinos de contenedor o SSH. Las sesiones bare locales no están disponibles. El destino
`podman` integrado funciona con una máquina Podman, por ejemplo desde Podman Desktop;
consulta [Windows nativo](/es/podman/#windows-nativo). El destino `docker` integrado funciona
con el motor Linux de Docker Desktop; consulta
[Windows nativo](/es/docker/#windows-nativo).

## Homebrew

```sh
brew tap brokkai/tap
brew trust brokkai/tap
brew install --formula brokkai/tap/mjolnir
```

Escribe el nombre completo de la fórmula. Un simple `brew install mjolnir` instala, en lugar de `mj`, un cask de Homebrew no relacionado y obsoleto con el mismo nombre. Las versiones recientes de Homebrew se niegan a cargar fórmulas de un tap hasta que confías en él; eso es lo que hace `brew trust`. La fórmula instala el mismo conjunto de binarios de la versión en el `libexec` de Homebrew y solo pone `mj` en el `PATH`.

## Mantener Mjolnir actualizado

En cada inicio interactivo, antes de iniciar el daemon, `mj` pregunta al canal desde el que se instaló si existe una versión más reciente. Si la hay, mj dice lo que encontró y pregunta `Upgrade now? [Y/n]` antes de cambiar nada. Responder `y` ejecuta la actualización correspondiente a tu método de instalación y reinicia mj con la nueva versión:

- Las instalaciones con el instalador de versiones en Linux, macOS y Windows descargan el archivo de la versión, verifican su archivo SHA-256 adjunto, actualizan la CLI y los binarios auxiliares incluidos, y reinician mj.
- Instalaciones con npm: mj ejecuta `npm install -g @brokkai/mjolnir@latest` para que npm siga siendo el dueño de `node_modules`. Las ejecuciones con `npx` son efímeras, así que mj solo muestra el comando.
- Instalaciones con Homebrew: mj ejecuta `brew update` (para que el índice local de fórmulas conozca la versión) y luego `brew upgrade --formula brokkai/tap/mjolnir` (el nombre simple `mjolnir` es un cask de Homebrew no relacionado).

Un `mj` de una versión de Rust (v3.1.0 o anterior) llega a la compilación de Go mediante esta misma comprobación; consulta [Pasar desde una versión de Rust](#pasar-desde-una-versión-de-rust). Una versión más reciente que no tenga el archivo para tu plataforma se notifica como una comprobación de actualizaciones fallida, y `mj` se inicia tal como está.

Cuando `mj` encuentra el daemon ejecutando una compilación distinta, solo lo reemplaza si su propia compilación es más reciente: una versión posterior o, dentro de una misma versión, una compilación de un commit posterior o, del mismo commit, aquella cuyo ejecutable se instaló en último lugar. Un `mj` más antiguo, como una copia obsoleta que aparece antes en el `PATH`, usa el daemon más reciente y lo indica. Cuando `mj` no puede saber qué compilación es más reciente, también conserva el daemon en ejecución y lo indica; entonces `mj daemon restart` lo reemplaza.

La comprobación contacta con el propio punto de acceso del canal —GitHub Releases, el registro de npm o el tap de Homebrew en GitHub— y se omite por completo en los comandos no interactivos, en las compilaciones de desarrollo o cuando `MJOLNIR_NO_UPDATE_CHECK` está definida. Define esa variable para desactivar por completo las comprobaciones automáticas de actualizaciones.

`mj update` hace la misma actualización sin preguntar, para un script u otro programa: instala la versión más reciente según tu método de instalación y termina, sin reiniciar nada. El siguiente comando `mj` que se conecte reemplaza el daemon en ejecución. En una ejecución con `npx` imprime el comando que hay que ejecutar, y en una compilación de desarrollo no cambia nada. `mj update --json` imprime un solo objeto JSON en lugar de una frase: `outcome` (`up_to_date`, `updated`, `manual` o `development_build`), `current` y, cuando hay una versión más reciente, `latest` y, para `manual`, el `command`. La [aplicación de escritorio](/es/desktop/) lo ejecuta cada hora, de modo que un `mj` que solo se usa a través de la aplicación se mantiene al día. Como lo pides por su nombre, `mj update` se ejecuta incluso cuando `MJOLNIR_NO_UPDATE_CHECK` está definida.

## npm o npx

El paquete de npm requiere Node.js 18 o posterior y es compatible con macOS y con Linux basado en glibc en x86_64 y ARM64. Un entorno Linux de WSL2 es compatible cuando cumple esos requisitos.

Instálalo de forma global:

```sh
npm install -g @brokkai/mjolnir
```

O ejecútalo sin una instalación global:

```sh
npx -y @brokkai/mjolnir
```

El paquete incluye el conjunto de binarios nativo para la plataforma seleccionada; no descarga ningún binario en el primer inicio. Windows nativo no es una plataforma de npm.

## Compilar desde el código fuente

Mjolnir está escrito en Go. Para compilarlo se necesitan Git, Python 3 y Go; `go/go.mod` indica la versión de Go, y un Go más antiguo descarga esa cadena de herramientas por sí solo. Clona el repositorio y compila `mj` y el worker de sesión para esta máquina:

```sh
git clone https://github.com/BrokkAi/mjolnir.git
cd mjolnir
go/scripts/build.sh
go/bin/mj --version
```

Usa el script en lugar de un simple `go build`: graba la identidad de la compilación en ambos programas, y `mj` rechaza un worker que no tenga esa marca. El resultado en `go/bin` es una compilación de desarrollo. Se niega a iniciar, reemplazar, detener o migrar el daemon y el almacén de tu Mjolnir instalado, así que dale una instancia propia:

```sh
go/bin/mj --instance dev
```

`go/bin/mj-worker` ejecuta las sesiones bare locales. Los destinos de contenedor y remotos necesitan, junto a `mj`, un worker de Linux para la arquitectura del destino, llamado `mj-worker-<target-triple>`. El módulo de Go es Go puro, así que se compila de forma cruzada desde cualquier host:

```sh
GOOS=linux GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=go/bin/linux-arm64 go/scripts/build.sh
cp go/bin/linux-arm64/mj-worker go/bin/mj-worker-aarch64-unknown-linux-musl
```

Para destinos x86_64, usa `GOARCH=amd64` y el nombre `mj-worker-x86_64-unknown-linux-musl`. La [referencia de configuración](/es/configuration/#sustituciones-de-procesos-y-rutas) trata la ruta del worker y las anulaciones de las descargas verificadas.

El programa auxiliar de dictado es un módulo aparte y la única parte que necesita un compilador de C:

```sh
go -C go/voice-worker build -o ../bin/mj-voice-worker .
```

Carga la biblioteca de audio del sistema en tiempo de ejecución, así que no se necesitan cabeceras de desarrollo de audio para compilarlo.

Los archivos de las versiones los genera `go/scripts/package-release.sh`, que empaqueta los programas anteriores para el sistema operativo en el que se ejecuta.

## Comprobar la instalación

```sh
mj --version
mj doctor
```

`mj doctor` comprueba el controlador, la configuración, las credenciales de los harness, los destinos y los workers necesarios. Resuelve los errores que indique antes de lanzar una sesión; la [guía de solución de problemas](/es/troubleshooting/) explica los fallos habituales.

## Primer inicio

Mjolnir ejecuta un agente de código y puede instalar su propia copia fijada cuando inicias
sesión. Elige **Configurar un agente gestionado** en la pantalla de bienvenida o en Configuración →
Perfiles de agente; Mjolnir crea el perfil y abre el inicio de sesión. Si ya
tienes un agente instalado y con la sesión iniciada, **Detectar perfiles** lo encuentra. DSH y
MiniMax Code no necesitan iniciar sesión en Mjolnir, así que cada uno necesita su clave de API:
`DEEPSEEK_API_KEY` o `MINIMAX_API_KEY`. Expórtala antes de iniciar `mj`, o déjala sin
definir y la configuración gestionada te pide la clave y la guarda en `secrets.toml`,
junto a `config.toml`. Luego ve a un directorio de proyecto y ejecuta `mj`:

```sh
cd path/to/your/repository
mj
```

El primer `mj` interactivo detecta automáticamente los agentes instalados, las claves de API exportadas a él que no requieren inicio de sesión y el repositorio de GitHub actual, y cada inicio posterior de `mj` sin argumentos agrega perfiles para los agentes recién instalados; `mj go`, `mj workspaces` y el nuevo inicio tras una actualización no lo hacen. Una breve bienvenida informa de los errores de requisitos previos, y las imágenes de contenedor se descargan en segundo plano. Usa **Detectar perfiles** en Configuración para volver a ejecutar la detección de agentes. `mj go` es un atajo para más adelante: recuerda la configuración de cada carpeta y vuelve a la última conversación de esa carpeta. El [inicio rápido](/es/quickstart/) recorre la primera sesión. Para una configuración desatendida o avanzada, consulta [configuración](/es/configuration/), [perfiles](/es/profiles/), [destinos](/es/targets/) y la [referencia de la CLI](/es/cli-reference/) completa.

## Desinstalar

Detén primero tus sesiones y el daemon; `mj daemon stop` por sí solo deja en ejecución los workers de sesión. El [inicio rápido](/es/quickstart/#detener-y-desinstalar) enumera lo que deja en ejecución cada forma de detener y qué archivos y directorios eliminar.
