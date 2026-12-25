---
title: Solución de problemas
description: Diagnosticar la configuración de Mjolnir, la autenticación, el PATH, las teclas del terminal, los destinos, el acceso web, los puntos de control y la recuperación.
sourceHash: "67a74cc3b6bb"
---

Empieza por el propio diagnóstico de Mjolnir. Sus comprobaciones comparten el
mismo código de validación de la configuración y de los destinos que se usa
durante la configuración inicial y el inicio, así que sus soluciones son más
útiles que una lista de comprobación genérica de paquetes.

## El ciclo que empieza por doctor

Ejecuta el informe legible por máquina:

```console
mj doctor --json
```

Luego:

1. Sigue cada comprobación cuyo estado sea `fixable`.
2. Vuelve a ejecutar `mj doctor --json`.
3. Repite hasta que ninguna comprobación sea `fixable`.
4. Si usas contenedores, termina con una prueba de extremo a extremo de un
   destino desechable:

   ```console
   mj doctor --json --smoke
   ```

`--smoke` va más allá de las comprobaciones estáticas de requisitos previos para
Podman, Docker y Apple container, en esta máquina o por SSH: lanza un contenedor
desechable, ejecuta algo en él y lo elimina. No hace una prueba de humo de un
entorno de ejecución bare en ninguna máquina. La prueba de Docker también
demuestra la ruta de directorios adjuntos con escritura de OverlayFS y la limpieza.

Para un traspaso autónomo a otro agente de código, genera las instrucciones de la
plataforma e incluye el informe JSON más reciente:

```console
mj doctor instructions --platform linux
# or
mj doctor instructions --platform macos
```

La salida legible por personas de `mj doctor` es cómoda en un terminal; JSON es
mejor para los ID exactos de las comprobaciones, la automatización y los informes
de incidencias. Una advertencia puede seguir siendo importante, pero solo
`fixable` significa que el ciclo de doctor no ha convergido.

`mj doctor` informa de un problema cuando Git en el controlador o en un destino
bare por SSH configurado es anterior a 2.39.5. Actualiza Git en la máquina
indicada. La revisión antes del push no puede revisar trabajo fusionado con una
versión anterior.

## La configuración falta, no es válida o procede de una compilación más reciente

Si `config.toml` no existe, ejecuta `mj` y abre **prefix+s Configuración** para
agregar o detectar un perfil de agente. Las opciones de destino local se
proporcionan automáticamente. Las sesiones en contenedores gestionados también
necesitan un bundle; una sesión bare, en cambio, selecciona un directorio
existente. Solo un directorio bare por SSH debe ser un proyecto Git con commits.

Para un error de TOML, corrige la ruta y el tipo exactos que indica
`mj doctor`. El esquema de Mjolnir rechaza los campos desconocidos en lugar de
ignorar en silencio un error tipográfico. Consulta la
[Referencia de configuración](/es/configuration/) para ver todos los campos.

Un Mjolnir más antiguo se niega a cargar una configuración escrita por última
vez por una compilación más reciente. Actualiza Mjolnir o usa la compilación más
reciente; no reduzcas a mano el valor de `version`.

## Un clon bare no contiene mis cambios locales

Cuando **Crear una copia de trabajo aislada** está marcada para una nueva sesión
bare, Mjolnir crea un clon independiente. Los cambios del origen no entran en ese
clon. Si esperabas ver archivos sin commit del directorio seleccionado,
examínalos allí, en la copia de trabajo seleccionada en el destino local o
remoto:

```console
git -C <project-directory> status --short --untracked-files=all
```

Para un clon respaldado por la red, haz commit y push del trabajo y selecciona la
rama que lo contiene; el valor predeterminado es la rama predeterminada del
remoto. Para trabajar directamente en el directorio seleccionado con sus cambios
actuales, desmarca **Crear una copia de trabajo aislada** en la revisión final.
Consulta [Destinos](/es/targets/#entornos-de-ejecución-bare)
y [Espacios de trabajo y bundles](/es/workspaces-bundles/).

## Un perfil de harness no está autenticado

Ejecuta el inicio de sesión a través de Mjolnir para que use el directorio
personal del perfil configurado:

```console
mj login --profile <profile-id>
```

Si existe exactamente un perfil, `--profile` es opcional, pero indicarlo elimina
la ambigüedad. Luego vuelve a ejecutar `mj doctor --json`. Si doctor sigue sin
encontrar una autenticación utilizable:

- confirma que `[profiles.<id>].home` apunta al directorio personal que usa esa
  cuenta del harness;
- asegúrate de que el inicio de sesión del harness terminó y escribió su marcador
  de autenticación normal dentro de ese directorio personal;
- comprueba que el tipo de perfil coincide con los archivos del directorio
  personal; y
- resuelve cualquier fallo del ejecutable o del `PATH` antes de repetir el inicio
  de sesión.

Un perfil de DSH no tiene inicio de sesión, y `mj login` lo rechaza. Se
autentica con `DEEPSEEK_API_KEY`: la clave guardada en el propio
`.credentials.yaml` de DSH, luego el entorno con el que se inició Mjolnir,
luego `.env` en el directorio personal de DSH y luego el `environment` del
perfil; `mj doctor` y la sesión rechazada indican cómo proporcionarla. Exporta la
clave antes de ejecutar `mj`, o ejecuta `mj daemon restart` después de
exportarla en un shell nuevo.

Para sesiones de Claude Code desatendidas o simultáneas, es preferible un token
de configuración de larga duración:

```console
mj login --profile <claude-profile-id> --setup-token
```

Evita que copias de sesión en competencia intenten rotar la misma concesión de
renovación OAuth de un solo uso. El comportamiento de las credenciales y sus
límites se explican en [Límites de
seguridad](/es/security/); los campos del perfil están en [Perfiles y
harness](/es/profiles/).

### La autenticación de GitHub falla dentro de un destino

Comprueba primero el controlador:

```console
gh auth status
```

Mjolnir sincroniza el token activo de `gh` con las sesiones no locales activas.
No copia claves SSH, y las sesiones locales sin aislamiento quedan excluidas de
esta sincronización de tokens. Autentica `gh` en el controlador, espera a la
siguiente sincronización y usa URL de Git HTTPS en los destinos aislados.

Para un repositorio configurado con `local`, las sesiones aisladas resuelven sus
remotos de red predeterminados de fetch y de push. Comprueba esas URL y la rama
predeterminada que anuncia el remoto de fetch. Los commits locales sin publicar y
los archivos modificados no se copian, así que limpiar el árbol de trabajo del
host no corrige un fallo de autenticación remota. Los repositorios sin remotos de
red requieren una sesión local sin aislamiento. Los puntos de control heredados
con puente al host no se pueden reanudar; inicia una nueva sesión respaldada por
la red. Consulta [Espacios de trabajo y bundles](/es/workspaces-bundles/).

## El harness existe en un shell, pero Mjolnir no puede lanzarlo

Mjolnir inicia el shell de la cuenta una vez por worker para conocer el entorno
que debe tener una sesión, y lo inicia como lo hace un terminal: como un shell
de inicio de sesión interactivo. Los archivos de inicio que lee un terminal
—`~/.zprofile` y `~/.zshrc` para zsh; `~/.bash_profile` y `~/.bashrc` para bash;
o `~/.tcshrc`/`~/.cshrc` y `~/.login` para tcsh/csh— también se leen, así que
una herramienta que un gestor de versiones como nvm, pyenv, asdf o mise pone en
el `PATH` es visible para las sesiones.

Hay dos cosas que siguen siendo distintas de tu terminal. Un alias o una función
del shell no forman parte del entorno, así que una sesión no puede lanzar una
herramienta que solo existe como alias o como función. Y un worker conserva el
entorno que descubrió al iniciarse, así que, después de cambiar un archivo de
inicio, detén y reanuda la sesión en lugar de esperar que un worker en ejecución
vuelva a leerlo.

`mj doctor` informa de qué shell inician las sesiones, cuánto tardó ese inicio y
qué `node`, `npm` y `npx` encontrará una sesión. Úsalo cuando una herramienta
funcione en tu terminal pero una sesión no pueda lanzarla.

Una opción explícita del perfil tiene prioridad sobre el descubrimiento:

```toml
[profiles.my-profile.environment]
PATH = "/opt/my-tools/bin:/usr/local/bin:/usr/bin:/bin"
```

Después de cambiar el entorno de un perfil, reinicia el worker o detén y reanuda
la sesión; un worker que ya está en ejecución no vuelve a leer continuamente los
archivos de inicio del shell. Las sesiones bare en esta máquina y por SSH no
lanzan un harness del entorno desde esta ruta: usan la versión exacta gestionada
por Mjolnir, y los harness basados en Node reutilizan un Node.js compatible del
host. DSH gestiona `@brokkai/dsh-acp@0.8.4` en su caché de harness y necesita
Node.js 24.9 o posterior; Mjolnir proporciona un Node.js 24.24.0 gestionado
cuando hace falta. Se puede reutilizar un `dsh-acp` compatible que ya esté en el
`PATH`. Kimi, Grok, Muse y OpenCode también descargan y verifican sus artefactos
fijados sin requerir `curl`, `tar` ni un instalador de shell del proveedor.
Mjolnir nunca invoca sudo para configurar los harness.

Las imágenes de contenedor deben exponer las herramientas necesarias en el
`PATH` normal de la imagen. Los comandos de shell `!` que pide el agente usan
`bash -lc`, por lo que su entorno puede diferir del entorno del worker y del
puente. Esa diferencia explica el caso habitual en que `!which tool` funciona
pero el inicio de la sesión dice que falta la herramienta. Consulta
[Imágenes de contenedor personalizadas](/es/custom-images/) y los campos del
perfil en la [Referencia de configuración](/es/configuration/).

## La tecla de prefijo no hace nada

Los comandos globales de Mjolnir se ejecutan a partir de una tecla de prefijo al
estilo de tmux (`ctrl+b` de forma predeterminada): púlsala, suéltala y luego
pulsa la letra del comando. Si pulsarla no hace nada, algo entre tu teclado y
Mjolnir la está interceptando:

- **tmux o GNU screen**, ejecutados con su propio prefijo predeterminado
  (`ctrl+b` para tmux, `ctrl+a` para screen), consumen la tecla antes de que
  Mjolnir la vea. Púlsala dos veces para enviar la tecla literal, igual que
  llegarías al atajo propio de cualquier otra aplicación en esa tecla desde
  dentro del multiplexor; o define otro `prefix` en `[keys]` para que las dos
  herramientas dejen de chocar.
- Un emulador de terminal o un entorno de escritorio también pueden asignar la
  misma tecla de forma global; revisa su configuración de atajos de teclado si la
  explicación del multiplexor no se aplica.

La tecla `?` sola sigue abriendo la ayuda mientras el foco está fuera de Prompt,
con independencia del prefijo. Consulta [Interfaz del terminal](/es/terminal-surface/#tecla-de-prefijo)
para la tabla predeterminada completa y la
[Referencia de configuración](/es/configuration/#teclas-keys) para reasignar el
prefijo.

## Un cambio en `[keys]` no surtió efecto

Una entrada de `[keys]` no válida es un error de configuración como cualquier
otro, e indica el campo exacto. Al iniciar, es fatal: Mjolnir se niega a
ejecutarse hasta que se corrija el archivo. Mientras Mjolnir ya está en
ejecución, el daemon vuelve a cargar `config.toml` continuamente, pero conserva
la última configuración correcta y solo registra una advertencia cuando falla
una recarga, así que un cambio erróneo puede parecer que no ha hecho nada en
lugar de parecer un error. Ejecuta `mj doctor` para ver el error de validación
actual, o reinicia Mjolnir para que lo notifique al iniciar.

## Un destino de contenedor no se inicia

Ejecuta la prueba de humo antes de cambiar la configuración de Mjolnir:

```console
mj doctor --json --smoke
```

Luego sigue el resultado específico del destino:

- **Podman:** debe ser sin root y tener una asignación válida de UID/GID
  subordinados. Ejecuta `podman info --format json` con el mismo usuario que
  ejecuta Mjolnir y comprueba que `host.security.rootless` es true y que
  `host.idMappings.uidmap` cubre los ID de contenedor 0 y 1; luego sigue
  [Podman para Mjolnir](/es/podman/). Para las sesiones en contenedor en macOS,
  usa Docker o Apple container.
- **Docker:** la CLI debe llegar a un daemon de Linux. Los directorios adjuntos de copia en
  escritura necesitan un soporte de OverlayFS que funcione en el host del sistema
  de archivos del daemon. Ejecuta `docker info` y sigue
  [Docker para Mjolnir](/es/docker/).
- **Apple container:** el controlador debe ser Apple silicon con macOS 26 o
  posterior. Mjolnir inicia automáticamente un servicio detenido al lanzar una
  sesión e instala el kernel predeterminado si hace falta. Consulta
  [Apple container](/es/apple-container/).
- **Apple container por SSH:** ejecuta
  `ssh <destination> /usr/local/bin/container --version` y
  `ssh <destination> /usr/local/bin/container system status --format json`
  con el usuario configurado. Instala el paquete firmado en Apple silicon con
  macOS 26 o posterior. Mjolnir inicia un servicio detenido en el inicio. Mjolnir encuentra `container` a través del `PATH` del sistema
  del Mac, así que no hace falta configurar el shell. Consulta
  [Apple container](/es/apple-container/).
- **SSH Podman:** ejecuta las comprobaciones de requisitos previos y de imagen de
  Podman en el host remoto con el mismo usuario que selecciona SSH. Consulta
  [SSH y SSH Podman](/es/ssh/).
- **EC2:** comprueba el host con `mj ec2 list --region <region>` y luego verifica
  su conexión SSH y su entorno de ejecución de Podman. Consulta
  [AWS EC2](/es/aws/).

Si el entorno de ejecución funciona pero el puente del harness no, lo más
probable es que a la imagen le falte un binario necesario, la versión de Node,
directorios de Mjolnir con escritura o el `PATH` normal del proceso. Compárala
con el contrato de [Imágenes de contenedor
personalizadas](/es/custom-images/).

### Un directorio adjunto pasó a ser de solo lectura

Es lo esperado cuando Mjolnir detecta un sistema de archivos que no puede
alojar con seguridad su capa superpuesta de copia en escritura, incluidos NFS,
SMB, FUSE, los sistemas de archivos de la familia FAT y un OverlayFS ya
superpuesto. El aviso del inicio indica el sistema de archivos detectado.

Mueve el origen a un sistema de archivos Linux local compatible si necesitas
escribir, o mantenlo en solo lectura y escribe los resultados en el espacio de
trabajo de la sesión. Un directorio adjunto de copia en escritura con escritura nunca
escribe de vuelta en el origen. Consulta
[Destinos de contenedor](/es/containers/).

## El visor web no está disponible

Empieza con:

```console
mj daemon status
```

El estado incluye la versión y el PID del daemon, el estado del visor, la URL, el
código de acceso y el motivo de cualquier repliegue a loopback. Luego comprueba
estos casos:

- Si el visor está desactivado, establece `phone.enabled = true` y ejecuta
  `mj daemon restart`.
- Sin TLS de confianza, el visor solo sirve intencionadamente en
  `http://127.0.0.1:3765` de forma predeterminada. No es accesible desde otro
  dispositivo.
- El acceso automático por la tailnet requiere MagicDNS y HTTPS Certificates de
  Tailscale. Actívalos y luego ejecuta `mj daemon restart`. La emisión del
  primer certificado puede tardar unos 30 segundos.
- TLS explícito requiere tanto `phone.tls_cert` como `phone.tls_key`. Mjolnir
  rechaza un enlace en texto plano fuera de loopback y un par de claves
  configurado a medias.
- Cinco códigos de seis dígitos incorrectos provocan un bloqueo de 30 segundos;
  los bloqueos repetidos crecen hasta una hora. Espera al bloqueo indicado en
  lugar de reintentar continuamente.

Consulta [Interfaz web](/es/web-viewer/) para la configuración,
[Límites de seguridad](/es/security/) para su modelo de autenticación y la
[Referencia de configuración](/es/configuration/) para `[phone]`.

## Las exportaciones de bundles o las actualizaciones siguen esperando

Las exportaciones de bundles en vivo y el reemplazo de workers requieren un
límite sin actividad. Una sesión no se considera sin actividad mientras quede cualquiera de estos:

- un prompt del usuario activo o un turno autónomo del harness;
- un prompt o un cambio de configuración en cola;
- un comando de shell del usuario;
- un terminal o un comando en segundo plano propiedad del agente; o
- una barrera de punto de control ya en curso.

Examina la sesión seleccionada y su cola. Cancela solo el trabajo que estés
dispuesto a interrumpir; un comando en segundo plano puede ser trabajo real del
agente incluso después de la última respuesta visible. Una vez que termina todo
el trabajo, las actualizaciones de los workers detectan automáticamente el
estado inactivo; reintenta una exportación de bundle aplazada. Lee
[Durabilidad y recuperación](/es/durability/) para conocer las garantías exactas.

## La suspensión falló o una sesión necesita recuperación

Una suspensión normal no destruye un destino a menos que su archivo de
recuperación supere las comprobaciones de suma de comprobación y de frontera.
Por eso, un fallo de suspensión normalmente no es destructivo: lee el error
exacto del punto de control o del destino, repara el problema de almacenamiento o
de conexión y luego elige **Reintentar la suspensión** en el cuadro de diálogo
del fallo, o vuelve a ejecutar **Suspender la sesión…** desde la paleta de
comandos. Si sigue siendo imposible un punto de control nuevo pero existe un
archivo verificado más antiguo, el cuadro de diálogo del fallo también ofrece
**Descartar los cambios desde el punto de control…**. Eso elimina el destino
activo sin un archivo nuevo y puede perder todos los cambios posteriores al
punto de control más antiguo, pero deja la sesión reanudable. **Destruir la sesión…** es distinto: elimina el destino, el archivo y el registro
de forma permanente.

Si un destino gestionado sigue en ejecución pero ha desaparecido del estado del
controlador, examínalo sin modificarlo:

```console
mj recover scan --json
```

Adopta el recurso exacto que reconozcas:

```console
mj recover adopt --session <session-id> --target <target-id>
```

Los recursos creados antes de los marcadores de propiedad actuales también
pueden necesitar `--profile` y `--bundle`. La adopción se vuelve a conectar al
worker existente y a su diario más reciente en el destino; reanudar solo desde
un archivo puede dar un estado más antiguo.

Una sesión puede tener más de un contenedor en un destino, por ejemplo si se interrumpió un traslado. En ese caso, `scan` enumera cada contenedor con su nombre en la última columna. `adopt` no elige entre ellos: enumera los nombres y no cambia nada. Vuelve a ejecutar el comando con el que quieras:

```console
mj recover adopt --session <session-id> --target <target-id> --resource <name>
```

Destruye un recurso sin seguimiento solo después de confirmar que es el
correcto y que ningún trabajo más reciente necesita recuperación:

```console
mj recover destroy \
  --session <session-id> \
  --target <target-id> \
  --resource <name> \
  --confirm <session-id>
```

El valor de confirmación debe repetir el ID de sesión completo. `--resource` toma el nombre del contenedor o el ID de la instancia EC2 de la última columna de `scan`, y solo se destruye sin esta opción un worker que se ejecuta en un destino SSH bare, donde no hay contenedor ni instancia EC2. Sin `--resource`, `destroy` no cambia nada y muestra el comando completo para cada contenedor o instancia que podría eliminar. Para las
sesiones detenidas, perdidas o reintentables que ya están en el tablero, usa las
acciones de reanudación y recuperación descritas en
[Ciclo de vida de las sesiones](/es/sessions/).

## Falta el historial nativo, pero la copia de trabajo sobrevivió

Cuando se pierde el historial nativo del proveedor de una sesión (por ejemplo,
tras la pérdida de la capa escribible de un contenedor o la eliminación del
directorio personal de un harness) y no existe ningún punto de control de
recuperación que coincida, Mjolnir se niega a iniciar una conversación en blanco
con el antiguo ID de sesión. Deja la sesión en `Error`, conserva la copia de
trabajo que sobrevivió y conserva la transcripción canónica de Mjolnir.
Reintentar `mj resume` no volverá a crear el historial nativo que falta.

Mantén intacta la sesión fallida hasta haber rescatado el trabajo. No ejecutes
`mj destroy` primero.

Lee la transcripción que sobrevivió desde el almacén del controlador:

```console
mj transcript --session <old-id>
```

Una sesión de reemplazo también puede leer la conversación anterior con la
herramienta `read_session` de `mj-memory`.

Busca el ID de sesión con `mj history sessions`. Consulta las llamadas fallidas con `mj history actions --session <old-id> --failed`.

Examina los cambios con `mj diff --session <old-id>`.

Cuando la configuración de Git de la sesión sobrevivió, haz push de una rama de
recuperación e inicia una sesión nueva sobre ella:

```console
mj export --session <old-id> --kind branch --branch recovery/<old-id>
mj new --workspace <workspace> --bundle <bundle> --branch recovery/<old-id> "Continue from session <old-id>..."
```

Cuando el trabajo no tiene commit, no tienes acceso de push o la raíz del worker
se borró (por ejemplo, se perdió la capa escribible del contenedor), exporta un
parche, o un bundle de Git para el historial con commits, y recupera los archivos
sin seguimiento. Llévalos a una sesión nueva:

```console
mj export --session <old-id> --kind patch --out recovery.patch
mj fetch --session <old-id> --path <untracked-path>
mj new --workspace <workspace> --bundle <bundle>
mj put-file --session <new-id> --path recovery.patch recovery.patch
```

Aplica `recovery.patch` dentro de la nueva sesión. En un destino bare, inicia una
sesión nueva directamente sobre el directorio que sobrevivió con
`mj new --workspace <workspace> --project-directory <path>`.

`mj diff`, `mj export --kind patch`, `mj export --kind bundle` y `mj fetch`
preparan automáticamente el worker de control cuando el binario del worker
anterior se borró junto con la capa del contenedor. `mj export --kind branch`
requiere que la configuración de Git de la sesión siga presente en el destino.

Después de verificar el reemplazo, elimina la sesión fallida:

```console
mj destroy --session <old-id>
```

La destrucción indexa la conversación en el índice del historial antes de
eliminar los recursos de la sesión fallida. Consulta
[Qué sobrevive a un fallo](/es/durability/#qué-sobrevive-a-un-fallo)
para las garantías relacionadas.

## Notificaciones y Web Push

Comprueba el permiso de notificaciones del sistema operativo y el permiso de
notificaciones del navegador para el sitio. Web Push requiere un contexto
seguro: usa HTTPS, o HTTP por loopback en la máquina local. En iOS, agrega la
interfaz web a la pantalla de inicio y ábrela desde allí. Comprueba el estado de
push del dispositivo y prueba la entrega en la interfaz web; consulta
[Notificaciones](/es/notifications/).

## Dictado por voz

Si el dictado no está disponible, instala `mj-voice-worker` junto a `mj` o
establece `MJ_VOICE_WORKER` en su ejecutable. Permite el acceso al micrófono y
comprueba el dispositivo de entrada seleccionado; WSL puede necesitar un
servidor Pulse de WSLg accesible. Para los fallos de transcripción, revisa el
error notificado, que indica con qué transcribió el daemon. Sin un perfil de
Codex con la sesión iniciada en ChatGPT o con una clave de API de OpenAI, el
propio motor de voz del daemon transcribe, y el primer dictado espera mientras
se descargan unos 250 MB de GitHub: una descarga fallida se notifica y el
siguiente dictado lo vuelve a intentar. Ese motor necesita la biblioteca estándar
de C++ (`libstdc++`) en un host de daemon Linux. Consulta
[Dictado por voz](/es/terminal-surface/#dictado-por-voz).

## Qué compilación está en ejecución

El cliente en el que escribes los comandos y el daemon con el que habla son
programas separados y pueden ser versiones distintas, así que un informe de
error debe nombrar ambos.

- **El cliente:** `mj --version` imprime la versión, por ejemplo `mj 3.2.0`.
- **El daemon:** `mj daemon status` imprime la compilación del daemon en su
  primera línea, por ejemplo `(version 3.2.0+3c17f6cd, committed ..., built ...)`.
  La línea siguiente dice `This daemon runs this build.` cuando el cliente es
  esa misma compilación; si no, describe la compilación del cliente junto a la
  del daemon.
- **En el tablero:** el panel Espacios de trabajo muestra ambas. Su borde
  superior indica el cliente (`MJOLNIR v3.2.0`) y su borde inferior indica el
  daemon al que está conectado el tablero (`daemon 3.2.0+3c17f6cd`). El tablero
  pregunta al daemon cada dos segundos, por lo que el borde inferior sigue a un
  daemon que se reemplaza mientras el tablero sigue abierto y queda vacío
  mientras ninguno responde. Una barra lateral estrecha lo acorta a
  `daemon 3.2.0`.
- **En el visor web y el cliente de escritorio:** ambos los sirve el daemon, así
  que la versión que muestran (`Mjolnir v3.2.0`) es la del daemon.

Las versiones hasta la 3.1.0 se compilaron a partir del código fuente original
de Mjolnir en Rust; consulta
[Pasar desde una versión de Rust](/es/install/#pasar-desde-una-versión-de-rust).

## Recopilar diagnósticos útiles

Cuando las soluciones integradas no bastan, recopila:

- `mj --version` y la primera línea de `mj daemon status`, el sistema
  operativo, la arquitectura, el ID del perfil de harness y el ID del destino
  (consulta [Qué compilación está en ejecución](#qué-compilación-está-en-ejecución));
- la salida más reciente de `mj doctor --json`;
- el error exacto del inicio, del punto de control, de la reanudación o del
  visor; y
- el `mj-daemon-*.log` más reciente en el subdirectorio `logs/` del directorio
  de datos de la plataforma de Mjolnir, que es el registro propio del daemon de
  larga duración; los archivos `mj-tui-*.log` y `mj-cli-*.log` de ese directorio
  corresponden a ejecuciones más breves del tablero y de comandos puntuales, y se
  conservan por separado.

Establece `MJ_DATA_DIR` solo cuando quieras reemplazar intencionadamente ese
directorio de datos de la plataforma. Los fallos de conexión del worker incluyen
el registro de salida del worker y el final de `worker.log` cuando Mjolnir
todavía puede llegar al destino, así que conserva la cadena de errores completa.
En Linux y macOS, un inicio nuevo del worker conserva el registro de la ejecución
anterior como `worker.previous.log`, junto al `worker.log` actual; en Windows,
cada inicio escribe su propio `worker-launch-<id>.log`.

No adjuntes a una incidencia archivos de autenticación de harness sin procesar,
tokens de GitHub, claves privadas TLS, archivos de recuperación ni un directorio
personal de perfil completo. Las rutas y las huellas de credenciales no secretas
pueden seguir siendo identificativas; revisa la salida de diagnóstico antes de
compartirla.
