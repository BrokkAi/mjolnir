---
title: Destinos de contenedor
description: Configurar un destino de contenedor desechable para Mjolnir e iniciar tu primera sesión aislada.
sourceHash: "665e81e745a0"
---

## Qué ofrecen los destinos de contenedor

Cada sesión en un destino de contenedor se ejecuta en su propio contenedor
desechable y etiquetado con uno de estos entornos de ejecución: Podman en Linux,
WSL2 o Windows nativo con una máquina Podman, Docker con un daemon Linux accesible
(incluida una VM en macOS o Docker Desktop en Windows nativo) o el
entorno de ejecución `container` de Apple en macOS 26 o posterior con Apple
silicon. Estos entornos de ejecución pueden funcionar en el host controlador o
en un host compatible por SSH. El aislamiento en contenedor siempre selecciona
la política de ejecución `unconstrained` de Mjolnir. El ajuste `permissions`
solo está disponible para un entorno de ejecución bare en una máquina SSH.
Mjolnir traduce la política al control propio del harness seleccionado:
`agent-full-access` de Codex, `bypassPermissions` de Claude Code, `auto` de Kimi
Code, la opción de inicio `--always-approve` de Grok Build, el ajuste de
configuración `"permission": "allow"` de OpenCode o `permission_mode` `allow`
de DSH.
Muse prepara `:ask-me`, selecciona las aprobaciones `allowAll`, desactiva la
revisión automática de muse-acp y desactiva solo el sandbox
(`--disable-sandbox`), de modo que se ejecuta sin comprobaciones de permisos,
como OpenCode. El adaptador `muse-native` selecciona su modo `allowAll` e
inicia `muse acp` con `--disable-sandbox`. El control de cualquier otro harness
aprueba todas las llamadas. Ten en cuenta que el modo de Kimi Code se llama
`auto`, pero no es una política de guardián que apruebe solo las llamadas de
bajo riesgo.

Las sesiones bare en localhost conservan las aprobaciones configuradas. Codex,
Claude Code, Grok Build, Muse Code y Antigravity ofrecen modos de guardián. Kimi
Code, OpenCode y DSH no: preguntan antes de usar herramientas (OpenCode mediante
un hook que agrega Mjolnir, DSH antes de cada escritura, comando y llamada a
herramienta MCP) y ejecutan todos los comandos directamente en el host sin
sandbox, así que el [guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir)
responde a esas solicitudes.

El contenido del repositorio de una sesión en contenedor siempre procede de un
clon por red. Una sesión local que ejecuta el agente en un directorio de esta
máquina puede, aun así, moverse o reanudarse en un contenedor: Mjolnir vuelve a
tomar una instantánea de esa copia de trabajo, el contenedor clona el propio
remoto de red de la copia de trabajo y la instantánea restaura sobre el clon,
en `/workspace/<session id>/<directory name>`, los commits sin push de la copia
de trabajo y sus cambios preparados y sin preparar en archivos con seguimiento. Cada
sesión obtiene su propio directorio en `/workspace`, de modo que dos sesiones en
un mismo host nunca trabajan en la misma ruta; las sesiones cuyo contenedor se
creó antes de esta versión conservan el `/workspace` compartido. Los archivos
sin seguimiento, los que Git ignora y todo lo que está fuera de la copia de trabajo no se trasladan,
y una copia de trabajo sin remoto de red no puede convertirse en un espacio de
trabajo de contenedor. Consulta
[Reanudar una sesión local en un contenedor](/es/sessions/#reanudar-una-sesión-local-en-un-contenedor).

Suspender una sesión primero escribe y verifica un archivo de recuperación y
luego elimina exactamente ese contenedor. Ningún espacio de trabajo mutable de
la sesión persiste después de la sesión, salvo lo que capturó el archivo de
recuperación y lo que hayas enviado con push a un remoto. Mjolnir puede
conservar objetos de Git de solo lectura en la caché de clones del host que se
describe más abajo.

Las sesiones de Podman y Docker, locales o por SSH, montan en `/tmp` un volumen
privado independiente respaldado por disco. Los archivos temporales usan
directamente el sistema de archivos del host en lugar de la capa superpuesta
escribible del contenedor, sin consumir una asignación de memoria tmpfs. El
directorio tiene los permisos habituales `1777` y funciona con usuarios de
imagen que no son root. Un directorio adjunto explícitamente en `/tmp`
conserva su comportamiento configurado.

Los archivos temporales quedan excluidos de los puntos de control. Suspender o
destruir la sesión elimina su contenedor y su volumen temporal. Las
actualizaciones del daemon, el uso normal de Reiniciar el agente y las
actualizaciones de contenedor que conservan el almacenamiento mantienen el
almacenamiento y los archivos temporales existentes. Los contenedores más
antiguos conservan su disposición de montajes original; Reiniciar nunca crea en
silencio un contenedor nuevo para cambiar esa disposición.

En las sesiones de Podman que usan un volumen de espacio de trabajo o un
almacenamiento de espacio de trabajo gestionado por el host, el montaje cubre
`/workspace/<session id>`; el propio directorio padre `/workspace` sigue en la
capa superpuesta escribible del contenedor. Las sesiones antiguas cuyo espacio
de trabajo registrado es `/workspace` conservan esa ubicación de montaje.
Guarda los resultados duraderos dentro de los directorios de los repositorios
del proyecto: los archivos arbitrarios situados en otras partes del volumen del
espacio de trabajo no se incluyen en los puntos de control.

## Requisitos previos

Instala cada entorno de ejecución que quieras usar como destino:

- **Podman sin root 4.0 o posterior** en Linux o WSL2. Consulta
  [Podman para Mjolnir](/es/podman/) para los pasos de instalación y verificación.
- **Una máquina Podman** en Windows nativo, por ejemplo desde Podman Desktop. Consulta
  [Windows nativo](/es/podman/#windows-nativo).
- **Docker con un daemon Linux accesible**, incluidos Colima en macOS y
  Docker Desktop en Windows nativo. Consulta [Docker para Mjolnir](/es/docker/)
  para su contrato de OverlayFS y de ciclo de vida, y
  [Windows nativo](/es/docker/#windows-nativo).
- **La CLI `container` de Apple** en macOS 26 o posterior con Apple silicon.

Las versiones del controlador para Linux requieren glibc 2.28 o posterior. Los
workers de sesión son binarios musl estáticos independientes: las dos
arquitecturas de Linux se incluyen junto a `mj` como
`mj-worker-<arch>-unknown-linux-musl`. El controlador selecciona y sube el
worker que corresponde al contenedor o al host remoto. Los paquetes para macOS
también incluyen un `mj-worker` nativo para las sesiones bare locales.

## Imágenes de sesión

La imagen de sesión predeterminada es `ghcr.io/brokkai/mjolnir/session-base:latest`,
la imagen de sesión predeterminada de Mjolnir basada en Ubuntu 24.04, con
Node.js y los harness de agentes fijados preinstalados. Mjolnir instala en la
sesión el worker correspondiente.
Después de clonar, **Instalar las herramientas del proyecto** pregunta a mise
qué declaran la receta y los archivos de versión del repositorio, como
`mise.toml`, `rust-toolchain.toml` y `.nvmrc`, que la imagen no tenga. El
harness se inicia de inmediato y las herramientas que faltan se instalan en
segundo plano; al agente se le avisa cuando empieza la instalación y cuando
termina. Una instalación de herramientas fallida produce un aviso visible con
la ruta del registro.

Declara las dependencias en [Entornos de proyecto](/es/project-environments/).
Para no instalarlas en cada contenedor nuevo, usa `mj image build` para
publicar una imagen de proyecto y `mj image status` para comprobar su
asignación. Las imágenes de proyecto sustituyen la imagen del destino para su
plataforma. También puedes establecer directamente la `image` de un destino;
consulta [Imágenes personalizadas](/es/custom-images/).

Los contenedores de Podman locales y por SSH reciben `--cap-add=PERFMON`. El
perfilado con Podman sin root también necesita que el
`kernel.perf_event_paranoid` del host valga 1 o menos y un perfil de seccomp
que permita `perf_event_open` con `CAP_PERFMON`. Instala las herramientas de
perfilado en la receta del proyecto cuando las necesites.

## La imagen del daemon

Mjolnir publica `ghcr.io/brokkai/mjolnir/daemon` para `linux/amd64` y
`linux/arm64` para el [modo daemon en contenedor](/es/daemon-container/). Las
versiones publicadas usan una etiqueta de versión inmutable y las compilaciones
de desarrollo usan `:latest`. La imagen contiene Mjolnir y su worker. Mjolnir
instala los harness bajo demanda.

Las comprobaciones de cuota se ejecutan junto al daemon y nunca inician un
contenedor. Codex, Grok y Claude Code usan una CLI instalada en el `PATH` del
host; Grok también encuentra la copia del directorio `bin` de su perfil. Si
falta la CLI, Mjolnir prepara la misma instalación gestionada y fijada que usan
los workers bare. Si la preparación falla o la plataforma no es compatible, el
informe de cuota explica por qué el harness no está disponible. Las
comprobaciones de cuota no provocan la descarga de la imagen de la versión.

Los valores antiguos de `[quota] runtime` (`auto`, `host`, `podman` y `docker`)
se aceptan, pero se ignoran y se eliminan al guardar la configuración. Cuando el
daemon se ejecuta en un contenedor, prepara y ejecuta las comprobaciones de
cuota dentro de ese contenedor. Claude Code en macOS lee su inicio de sesión del
Keychain del host.

La imagen del daemon contiene el worker de sesión correspondiente en
`/opt/mjolnir/mj-worker` y registra su identidad de compilación en la etiqueta
`org.brokk.mjolnir.worker-build`. Para las imágenes de sesión que necesitan un
worker instalado, Mjolnir copia el binario correspondiente que está junto a `mj`.

## Actualizar las sesiones

Actualizar `mj` vuelve a conectarse a los workers existentes compatibles y
conserva sus contenedores. Las actualizaciones compatibles que solo afectan al
worker se hacen dentro del contenedor existente, bajo la reserva atómica de
inactividad del worker. Las sesiones nuevas usan la nueva imagen predeterminada;
las existentes conservan su imagen hasta una operación explícita del usuario.
Una actualización explícita del contenedor usa la imagen resuelta del destino e
instala sus herramientas de proyecto después de volver a conectar la copia de
trabajo.
**Reiniciar el agente** siempre conserva el contenedor actual y su sistema de
archivos.

**Actualizar el contenedor y reiniciar…** está disponible en el menú de la
sesión y como alternativa en el cuadro de diálogo Reiniciar cuando hay una
imagen configurada más reciente. Revisa la imagen actual y la de destino antes
de aceptar. La actualización vuelve a conectar los mismos montajes del espacio
de trabajo, temporal y de la caché de compilación. Transfiere por separado el
diario privado del worker y el estado del harness, sin reconstruir el espacio de
trabajo a partir de un punto de control. Los archivos de la capa escribible del
contenedor, incluidos los paquetes instalados manualmente, pueden perderse; un
punto de control no conserva el entorno completo.

Los workers ocupados terminan primero el trabajo aceptado. Las actualizaciones
pendientes sobreviven al reemplazo del daemon, no retrasan el relevo del daemon
y se pueden cancelar antes de que empiece el reemplazo. Una actualización
fallida conserva su almacenamiento y su intención de recuperación. Se admiten
los contenedores propios de Podman/Docker, locales y por SSH, con espacios de
trabajo escribibles montados de forma independiente. Los espacios de trabajo que
solo existen en la capa (incluidos los espacios de trabajo predeterminados de
Docker), los montajes transitorios de copia en escritura, los contenedores hijos
prestados, los contenedores de Apple y las sustituciones de motor no compatibles
producen un error de conservación antes de detener el worker.

Usa `mj upgrade-container --session <id>` para obtener una vista previa, agrega
`--acknowledge-writable-layer-loss` para ponerla en cola o usa `--cancel` para
cancelar una solicitud pendiente. La [API HTTP](/es/api-reference/#actualizaciones-de-contenedores)
ofrece la misma semántica de vista previa, confirmación y cancelación.

## Elegir un entorno de ejecución en la interfaz

Crea una sesión y elige un entorno de ejecución local en el selector de destino.
Mjolnir comprueba su disponibilidad en segundo plano y bloquea las opciones no
disponibles. Inicia un servicio detenido y luego pulsa **prefix+shift+r** para
volver a comprobarlo.

Usa **prefix+s Configuración → Entornos de ejecución** para sustituir la imagen
del contenedor, los recursos predeterminados o el entorno, o para agregar una
conexión SSH o EC2.

Una imagen básica como `ubuntu:24.04` también funciona si la introduces aquí:
Mjolnir instala Git y GitHub CLI mediante el gestor de paquetes de la imagen y
descarga él mismo Node y los artefactos de los harness la primera vez que una
sesión los necesita. Ese trabajo se ejecuta dentro de cada contenedor nuevo, lo
que ralentiza el inicio de la sesión. Una imagen de proyecto precompilada evita
repetir la instalación de las herramientas del proyecto.

Los destinos de contenedor usan `pull_policy = "auto"` de forma predeterminada.
Con ese valor predeterminado, los inicios de Podman y Docker no esperan a
un registro: arrancan a partir de la imagen que el host ya tiene y solo la
descargan cuando el host no tiene ninguna copia.

Unos segundos después de que arranque el daemon de Mjolnir, este descarga todas
las imágenes de contenedor configuradas que el host no tiene, para que tu
primera sesión no espere al registro. Participan Podman local, Docker local,
Podman por SSH, Docker por SSH, Apple container y Apple container en una
máquina SSH. El tablero muestra «Descargando la imagen ...» mientras se ejecuta
una descarga y «La imagen ... está lista» cuando termina. Si creas una
sesión mientras su imagen aún se está descargando, la sesión muestra una etapa
«Descargar la imagen» y espera a esa descarga en lugar de iniciar una segunda.

El daemon también refresca una vez por hora las imágenes remotas `:latest`
elegibles y elimina las imágenes huérfanas que deja cada descarga. Las
etiquetas con versión y las referencias por digest se descargan una vez si no
están y después solo se comprueban, porque su contenido no puede cambiar. Una
imagen `localhost/...` no se puede descargar en absoluto; si falta, el daemon
lo informa una sola vez en lugar de cada hora.

Establece `pull_policy` junto a `image` en `always`, `newer`, `missing` o
`never` cuando un destino necesite una política explícita. En Podman y Docker,
`always` o `newer` descarga la imagen durante el inicio y la refresca
cada hora en segundo plano. Apple evalúa la política durante el
aprovisionamiento. Solo `never` mantiene una imagen completamente fuera de la
descarga de arranque. Los contenedores existentes en ejecución nunca se
reemplazan in situ.

## Caché de clones de Git

Podman local, Docker local, Podman por SSH, Docker por SSH, Apple container y
Apple container en una máquina SSH guardan en caché los objetos de los
repositorios de GitHub en `~/.cache/mjolnir/git` del usuario del host de
contenedores. Antes del inicio, Mjolnir refresca un espejo bare y crea una
instantánea aislada de la sesión cuyos objetos inmutables se comparten mediante
enlaces duros normales del sistema de archivos. La instantánea se monta en solo
lectura y el clon normal dentro del contenedor toma prestados sus objetos, de
modo que la selección de rama, los filtros de checkout y el comportamiento de
Git propio de la imagen no cambian.

Es una optimización, no un requisito previo. Si Git en el host, las
credenciales o la clonación local con enlaces duros no están disponibles,
Mjolnir informa del fallo de caché y usa el clon normal por red. El primer
inicio llena igualmente el espejo completo. Mjolnir elimina las
instantáneas de sesión después de su contenedor, elimina los espejos que no se
han usado en 30 días y aplica un límite flexible de 20 GiB que descarta primero
lo usado menos recientemente. La caché puede contener objetos de repositorios
privados y se crea con permisos solo para el usuario. Puedes eliminar
`~/.cache/mjolnir/git/mirrors` mientras ningún inicio lo esté
actualizando; no elimines el directorio `sessions` mientras haya contenedores
gestionados en ejecución.

## Verificar con `mj doctor`

```console
mj doctor --json
```

Esto imprime una matriz legible por máquina de comprobaciones de requisitos
previos. Resuelve cada comprobación que aparezca como `fixable` —cada una indica
qué falla y cómo corregirlo— y luego vuelve a ejecutar `mj doctor --json`.
Repite hasta que no quede ninguna. El conjunto de comprobaciones que ejecuta
Mjolnir sigue creciendo, así que considera determinante el estado `fixable` en
lugar de buscar nombres de comprobación concretos.

Cuando todas las comprobaciones pasen, ejecuta el mismo comando con `--smoke`
para una prueba de extremo a extremo: crea y elimina un contenedor desechable,
lo que confirma que todo el recorrido funciona más allá de las comprobaciones
estáticas de requisitos previos. En Docker, también verifica un directorio
temporal adjunto. Comprueba la copia en escritura y la limpieza de volúmenes en
Docker nativo de Linux, y el acceso de solo lectura en Docker respaldado por una
VM.

```console
mj doctor --json --smoke
```

## Primera sesión

```console
mj
```

Esto abre la interfaz del terminal de Mjolnir. Pulsa **Crear** o **prefix+c**
desde cualquier parte para abrir el asistente completo de nueva sesión.
Te guía para elegir un perfil, un destino y un bundle.

Antes del inicio, puedes ajustar la asignación de CPU y memoria del
contenedor. El asistente empieza con la asignación recordada para ese host
físico, o con 4 CPU y 8 GiB cuando no se ha recordado ninguna. La asignación
mínima aceptada es de 2 CPU y 4 GiB. Marca **Guardar como dimensionamiento
predeterminado** para recordar el tamaño seleccionado para ese host físico;
déjalo sin marcar para conservar el valor predeterminado anterior:

| Tecla | Efecto |
| --- | --- |
| `+` | Duplica la asignación actual |
| `-` | Reduce a la mitad la asignación actual |
| `c` | Agrega 8 CPU |
| `m` | Agrega un 50 % más de memoria |
| `r` | Restablece la base de 4 CPU/8 GiB |

Mjolnir también muestra cuánta CPU y RAM queda después de contar todos los
contenedores activos del host físico y una reserva para el sistema operativo del
host. La sobreasignación de CPU produce una advertencia y el inicio
continúa. Docker y Podman también permiten la sobreasignación de RAM con una
advertencia, incluso en un Mac: sus límites son techos, no memoria reservada por
contenedores inactivos. Solo los destinos `container` de Apple rechazan la
sobreasignación de RAM, porque sus VM no devuelven a macOS la memoria liberada.
Crear, reanudar y mover aplican la misma política. Mjolnir no detiene sesiones
automáticamente.

El asistente termina en una pantalla de revisión donde puedes agregar, editar o
quitar directorios adjuntos antes del inicio. Cada directorio adjunto tiene
un modo de acceso:

| Modo | Efecto |
| --- | --- |
| `ro` (predeterminado) | El contenedor puede leer el directorio, pero no modificarlo. |
| `cow` | El contenedor escribe en una capa superpuesta privada de copia en escritura. El directorio de tu host nunca cambia. |
| `rw` | Las escrituras del contenedor van directamente al directorio de tu host. |

Podman y Docker construyen `cow` con OverlayFS, que algunos sistemas de archivos
no pueden alojar. Cuando Mjolnir encuentra un origen en NFS, SMB, FUSE, un
sistema de archivos de la familia FAT u otra capa superpuesta, el asistente no
ofrece `cow` para él, y un directorio adjunto `cow` existente se monta en su
lugar en solo lectura, con un aviso mientras se lanza la sesión. Apple container
y Docker a través de una carpeta compartida de VM también montan en solo
lectura los directorios adjuntos `cow`, tanto en hosts locales como SSH. Los
directorios adjuntos `rw` explícitos siguen siendo escribibles.

Los nuevos contenedores de sesión de Podman sin root se ejecutan con uid y gid
`0:0` en el espacio de nombres de usuario predeterminado de Podman. El uid 0 del
contenedor corresponde a la cuenta que ejecuta Mjolnir, así que los directorios
adjuntos de lectura y escritura, el espacio de trabajo y la caché de mbx son
escribibles y los archivos creados allí te pertenecen en el host. Mjolnir
establece `HOME=/home/hel` al crear estos contenedores. Un shell de inicio de
sesión de root puede restablecer `HOME` a `/root`, el directorio personal de la
cuenta root en passwd; Mjolnir escribe la identidad de Git heredada y la
configuración de comportamiento en `/home/hel/.gitconfig`. La configuración de Git
global de la sesión del worker incluye ese archivo por su ruta absoluta, con
independencia del `HOME` del worker o del harness. La ruta incluida se guarda
con la configuración de inicio del worker y se aplica cuando un worker se
reinicia, se reanuda o se actualiza. Los perfiles de harness siguen preparados
en `/var/lib/hel/profiles/<session>`. Así se evita copiar las capas de la
imagen y cambiar su propietario. Los contenedores existentes conservan el
usuario y el HOME registrados al crearse; Podman exec usa esos valores
predeterminados guardados cuando se reanuda una sesión antigua detenida, y se
aplica la misma inclusión absoluta de la configuración de Git. Docker y Apple
container conservan su comportamiento actual de usuario de imagen.

## Caché de compilación (mbx)

Las sesiones de Rust en destinos de contenedor de Podman y Docker pueden
compartir una caché de compilación [mbx](https://github.com/jdx/mr-boxington)
por host de contenedores cuando ese host Linux tiene instalado mbx 1.22.0 o
posterior. mbx envuelve Cargo: busca cada acción del compilador en un almacén
direccionado por contenido y restaura la salida en caché en lugar de recompilar.
La segunda sesión que compila un proyecto en un host reutiliza el trabajo de la
primera.

Mjolnir lo activa para una sesión cuando se cumplen todas estas condiciones:

- El destino es Podman o Docker, local o por SSH, incluido el destino Podman de
  un host EC2 creado con `mj ec2 create`. Los destinos `container` de Apple y
  los destinos bare nunca tienen caché de compilación.
- El repositorio principal tiene un `Cargo.toml` en su raíz. No se detecta un
  espacio de trabajo de Cargo en un subdirectorio.
- El directorio de caché resuelto está en un sistema de archivos que admite
  reflinks, que es lo que hace que restaurar una salida en caché no cueste casi
  nada.
- El host de contenedores tiene mbx 1.22.0 o posterior. Si no está instalado o
  la versión es anterior, las sesiones de ese host se quedan sin la caché
  compartida.

El directorio de caché está en el host de contenedores y se monta en lectura y
escritura dentro del contenedor en la misma ruta absoluta. Mjolnir no guarda
nada más en él. Cada sesión obtiene su propia copia del ejecutable del host en
`mbx`, dentro de su directorio de worker; el motor de contenedores la copia en
el host de contenedores (nunca a través de la máquina que ejecuta Mjolnir),
comprueba en el contenedor que tiene la versión esperada y la coloca en su
sitio con un cambio de nombre antes de instalar el lanzador de Cargo de mbx. La
copia se refresca cada vez que el worker de la sesión se inicia, se actualiza
o se restaura, de modo que una actualización de mbx en el host llega a una
sesión en ejecución en su siguiente reinicio de ese tipo; una compilación en
curso conserva el ejecutable que ya abrió. Si el mbx nativo no está o es
demasiado antiguo, la sesión se ejecuta sin la caché. No se sincroniza nada
entre hosts, y Mjolnir nunca ejecuta la recolección de basura de mbx: el propio
mbx del host y la recolección automática dentro de los contenedores son los
únicos recolectores.

Los contenedores leen una instantánea de la configuración de mbx del host,
tomada cada vez que se lanza el worker de una sesión y guardada en el propio
directorio de control del contenedor (`/var/lib/hel/mbx-config`), que el
montaje compartido no cubre. La instantánea mantiene `cache_dir` y
`[target] root` con los valores con los que se creó el contenedor, porque solo
esas rutas están montadas. Edita el resto de la configuración del host como de
costumbre; las sesiones recogen el cambio en su siguiente reinicio.

No pongas el enlazador en la configuración del host: cualquier selección de enlazador de mbx, gestionado (`mold@<version>`) o `path:`, hace que rustc
enlace a través de `clang`, así que todas las imágenes del host necesitarían
clang, y un enlazador `path:` también tendría que existir en esa ruta dentro de
cada imagen. Un proyecto que quiera un enlazador más rápido selecciona uno
gestionado en el `.mbx.toml` de su espacio de trabajo e instala clang mediante
su [receta de proyecto](/es/project-environments/):

```toml
# .mbx.toml at the repository root
[linker]
default = "mold@2.42.1"
```

### Configuración

El almacenamiento en caché está activado de forma predeterminada donde se
admite. Configúralo en **Máquinas → [máquina] → Cachés de compilación**
dentro de Configuración, o busca **mbx**, **cache** o **build cache**. Cada
máquina controla la caché que comparten sus entornos de ejecución de
contenedores:

| Ajuste | Valor predeterminado si está vacío |
| --- | --- |
| Activado | Activado cuando el host tiene un mbx compatible y el sistema de archivos de la caché admite reflinks. |
| Directorio de caché | El directorio que indica la configuración de mbx del host. Un mbx ausente o demasiado antiguo no obtiene una caché de reserva. |
| Límite de tamaño de la caché | La propia configuración de mbx del host. Configura los límites en la máquina con mbx. |
| Permisos de compilación simultánea | El ajuste del planificador de mbx del host, compartido por todas las compilaciones de la máquina. |
| Presupuesto de memoria para la admisión de compilaciones | El ajuste del planificador de mbx del host. Pondera la admisión de compilaciones simultáneas; no es un límite estricto de memoria. |

Los dos controles del planificador están en
`[machines.<id>.build_cache.scheduler]` de `config.toml`. Deja cualquiera de
ellos vacío para usar el valor predeterminado de mbx. La referencia de
configuración documenta los tamaños de memoria aceptados y la opción `none`.

Al abrir la página de caché de compilación de una máquina, se piden estos
valores a su host, de modo que cada campo vacío muestra lo que usaría realmente
una sesión allí, como `/mnt/fast/mbx-cache`. Cuando las sesiones de ese host se
ejecutan sin la caché, la página explica por qué. Si mbx no está o es demasiado
antiguo, instálalo o actualízalo desde
**Configuración › Preparación › Máquinas**.

`mj doctor` comprueba la versión nativa de mbx en cada host de Podman o Docker
configurado cuando la caché de compilación está activada. Una versión ausente o
demasiado antigua produce una advertencia de que las sesiones se ejecutarán sin
la caché compartida y remite a **Configuración › Preparación › Máquinas**. La
advertencia no hace fallar a doctor, porque la caché es opcional.

Cuando el host tiene `~/.config/mbx/config.toml`, Mjolnir prepara una copia
privada para la sesión y la enlaza dentro del contenedor para que mbx use la
configuración propia del host. Si ese archivo
reubica `[target] root` fuera del directorio de caché, ese directorio también
se monta en lectura y escritura en su propia ruta.

Dentro de la sesión, `cargo` es un pequeño lanzador que invoca el mbx de la
sesión mediante su modo compatible de shim de Cargo; mbx encuentra debajo el
Cargo real de la imagen. El PATH de la sesión también incluye un lanzador `mbx`
para esa misma copia de la caché.
`mbx stats` informa de lo que contiene la caché.

## Dos datos útiles

Si la CLI `gh` de la máquina que ejecuta Mjolnir está autenticada, Mjolnir
sincroniza continuamente su token de GitHub activo con todas las sesiones
activas no locales. Eso incluye los contenedores gestionados, EC2, Podman por
SSH y los destinos SSH sin aislamiento, y permite que `gh` y los push de Git por
HTTPS funcionen sin copiar claves SSH. El token nunca entra en un archivo de
recuperación. Por tanto, los destinos SSH sin aislamiento quedan dentro del
límite de confianza del token; las sesiones en localhost se excluyen
deliberadamente. Un inicio de sesión de slopcop en esa máquina llega a las
mismas sesiones de la misma forma, así que un agente puede ejecutar allí
comprobaciones de `slopcop` sin volver a iniciar sesión.

Si Mjolnir o el host fallan, los contenedores que gestionaba pueden quedar
huérfanos: siguen en ejecución, pero Mjolnir ya no los registra en su estado.
Usa `mj recover` para encontrarlos y recuperarlos:

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
mj recover destroy --session <session-id> --target <target-id> --resource <container> --confirm <session-id>
```

`scan` lista los contenedores gestionados que existen, pero no están en el
estado de Mjolnir. `adopt` vuelve a conectar uno a Mjolnir como sesión
registrada; agrega `--profile` y `--bundle` cuando el contenedor huérfano es
anterior a las marcas de propiedad de Mjolnir y no se puede asociar
automáticamente a un perfil y un bundle. `destroy` elimina uno sin adoptarlo
primero. Necesita `--resource` con el nombre del contenedor, que aparece en la última columna de `mj recover scan`. Sin `--resource`, `destroy` no cambia nada y muestra el comando completo para cada contenedor que podría eliminar. El valor de `--confirm` debe repetir exactamente el ID de la sesión, como
protección contra la destrucción del contenedor equivocado.
Si una sesión tiene más de un contenedor en el destino, `adopt` también necesita `--resource`.
