---
title: Espacios de trabajo y bundles
description: Organizar las sesiones de Mjolnir, componer proyectos de varios repositorios, usar remotos de Git en red y comprender la memoria persistente del proyecto.
sourceHash: "efa0f473d8cd"
---

Los espacios de trabajo y los bundles resuelven problemas distintos:

- Un **espacio de trabajo** es una vista con nombre del plano de control. Agrupa las sesiones activas,
  los borradores y el estado de lectura de un contexto de operador.
- Un **bundle** es la forma configurada de un proyecto. Indica a un destino gestionado qué
  repositorios debe obtener y cuál es el directorio de trabajo principal del
  agente.

Son independientes a propósito. El mismo bundle pueden usarlo sesiones de
varios espacios de trabajo, y un espacio de trabajo puede contener sesiones de varios bundles.
La memoria persistente del proyecto sigue la identidad del proyecto, no el nombre del espacio de trabajo.

## Los espacios de trabajo organizan el tablero

Ejecuta `mj` para abrir un espacio de trabajo. Si no existe ninguno, Mjolnir crea uno con el
nombre del directorio actual y luego deja el tablero listo para que crees explícitamente una nueva
sesión. Si no, abre el espacio de trabajo solicitado o el abierto más
recientemente. Usa cualquiera de estas formas cuando quieras elegir explícitamente:

```console
mj workspaces
mj --workspace "Release work"
```

`--workspace` compara los nombres sin distinguir mayúsculas de minúsculas. En la interfaz del terminal, un
panel Espacios de trabajo de tres filas con borde se sitúa encima de Sesiones. Su botón `≡` de la derecha
abre el gestor de espacios de trabajo. Desde el teclado, enfoca el panel Espacios de trabajo,
pasa de las pestañas a `≡` con `Tab` o `Right` y luego pulsa `Enter`;
`Shift-Tab` desde el panel Sesiones también lleva a él. La paleta de comandos también
incluye **Espacios de trabajo** (`prefix+shift+n`). Seleccionar una pestaña, o
pulsar una flecha mientras las pestañas de espacios de trabajo tienen el foco, cambia de inmediato el filtro
de sesiones activas. Las pestañas son vistas
locales, así que las sesiones de otros espacios de trabajo siguen ejecutándose de forma independiente. El visor
web muestra cada espacio de trabajo como una pestaña separada. La interfaz del terminal necesita
al menos 60 columnas.

El gestor puede crear, renombrar y eliminar espacios de trabajo y recuperar borradores. Los nombres
se recortan, deben tener entre 1 y 64 caracteres Unicode, no pueden contener caracteres de control
y son únicos sin distinguir mayúsculas de minúsculas. Por tanto, `Release work` y `release work`
nombran el mismo espacio de trabajo. Eliminar el último espacio de trabajo deja el gestor abierto;
Mjolnir no crea una sesión automáticamente.

### Espacios de trabajo sin terminal

Un script no necesita el tablero. `mj workspaces list` muestra los
espacios de trabajo, y `mj workspaces create <name>` crea uno, o bien selecciona el que
ya lleva ese nombre, así que es seguro ejecutarlo antes de cada sesión. Ambos
son clientes ligeros de `GET` y `POST /api/v1/workspaces`; consulta la
[referencia de la API HTTP](/es/api-reference/#listar-los-espacios-de-trabajo).

`mj new` usa el espacio de trabajo del directorio del proyecto, o el único espacio de trabajo,
cuando no se indica ninguno. Una instancia nueva no tiene ninguno; crea uno primero:

```console
mj workspaces create agents
mj new --workspace agents --project-directory . "Review this project"
```

El endpoint HTTP de creación de sesiones solo puede deducir el espacio de trabajo cuando existe
exactamente uno. Ninguna de las dos interfaces crea un espacio de trabajo `default` implícito para una nueva
sesión. Un `mj` sin argumentos sigue creando su primer espacio de trabajo del tablero a partir del nombre
del directorio actual.

### Qué pertenece a un espacio de trabajo

Un espacio de trabajo es dueño de la presentación activa de:

- las sesiones activas y el orden elegido para ellas;
- las fronteras de lectura de cada cliente;
- los borradores de terminal desconectados; y
- los borradores de conversación de cada navegador.

El estado de lectura y los borradores del navegador son específicos de cada cliente, así que abrir una sesión en tu
teléfono no consume el marcador de no leído de otro terminal ni le quita su texto sin
enviar. El daemon sigue siendo el dueño de las sesiones en sí.

Los historiales suspendidos son candidatos globales a reanudarse. Reanudar uno lo mueve al
espacio de trabajo desde el que lo reanudas, aunque su espacio de trabajo anterior se haya eliminado.
Por eso eliminar un espacio de trabajo que, por lo demás, está vacío no borra el historial de las
sesiones detenidas.

### Eliminar con seguridad

Eliminar un espacio de trabajo primero suspende sus sesiones activas, conservando copias de
recuperación verificadas y deteniendo sus subagentes de Mjolnir. La confirmación también
descarta los borradores desconectados y el texto sin enviar del cuadro de redacción. Solo después de que todas las suspensiones
tengan éxito, Mjolnir elimina el espacio de trabajo y sus borradores.

Si una suspensión falla o se cancela la eliminación, el espacio de trabajo y los borradores se mantienen;
las sesiones ya suspendidas siguen suspendidas. Reintenta después de resolver el fallo.
Los historiales de sesión conservados siguen disponibles en el selector global de reanudación y se pueden
reanudar en otro espacio de trabajo. Consulta [Durabilidad y recuperación](/es/durability/)
para las garantías de destrucción y recuperación a nivel de sesión.

Los espacios de trabajo se guardan en `mj.sqlite3`, no en `config.toml`. No agregues una
tabla `[workspaces]` al archivo de configuración.

## Los bundles definen proyectos gestionados

Los destinos de contenedor, de contenedor por SSH y EC2 parten de un bundle. Un bundle puede
contener un repositorio o reunir varios repositorios en un monorepo
virtual. Su `primary_repo` se convierte en el directorio de trabajo de la sesión ACP; cada uno de
los demás miembros se proporciona al harness como raíz adicional del espacio de trabajo.

```toml
[bundles.product]
primary_repo = "app"

[[bundles.product.repositories]]
id = "app"
github = "acme/app"
destination = "app"

[[bundles.product.repositories]]
id = "shared"
local = "/home/me/src/shared"
destination = "shared"
```

Esto produce, conceptualmente, un espacio de trabajo en el destino como este:

```text
<workspace-root>/
├── app/       ← primary working directory
└── shared/    ← additional workspace root
```

Los ID de bundle y de repositorio usan de 1 a 64 letras ASCII, dígitos, `.`, `-` o `_`;
`.` y `..` no son válidos. Los ID de repositorio deben ser únicos dentro del bundle, y
`primary_repo` debe nombrar uno de ellos.

Cada repositorio declara exactamente un origen:

- `github` acepta una URL de Git en cualquier host por HTTP(S), SSH (incluido
  `user@host:path`) o `git://`, además de la forma abreviada `owner/repository` de GitHub.
  Mjolnir elimina la información de usuario de HTTP antes de guardar el origen. Los nombres de usuario de SSH se quedan en
  la dirección. Los repositorios privados fuera de GitHub todavía no tienen una vía de credenciales en
  los contenedores.
- `local` nombra un repositorio de Git absoluto del lado del controlador cuya configuración de remotos
  de red se resuelve al crear la sesión. Sus commits locales y su árbol
  de trabajo nunca se copian en una sesión aislada.

`destination` es una ruta relativa no vacía bajo la raíz del bundle. No puede
contener `.` ni `..`, y dos rutas de destino no pueden solaparse. Por ejemplo, `api`
y `api/generated` no pueden coexistir porque una contendría a la otra.

Para un inicio aislado con `mj new --project-directory PATH`, Mjolnir lee la
URL de fetch de `origin` o del único remoto de la copia de trabajo en el host controlador.
Un proyecto creado así usa esa URL tanto para fetch como para push. La comprobación previa
interactiva del inicio muestra adónde se hará push.

Consulta la [referencia de configuración](/es/configuration/) para cada forma de origen aceptada
y cada regla de validación.

### Elegir los archivos del proyecto en el asistente

En una nueva sesión de terminal o web, elige un proyecto guardado o busca un repositorio.
En el terminal, **Agregar un proyecto** abre el explorador para un proyecto que no está guardado.
No necesitas crear ni nombrar un bundle primero. El selector de proyectos ofrece:

- **Recientes**: elige un proyecto en el que hayas trabajado antes.
- **GitHub**: explora los repositorios disponibles para la cuenta de GitHub con la sesión ya iniciada
  en el equipo que ejecuta Mjolnir, o busca por nombre. Si hace falta, el selector
  explica cómo instalar GitHub CLI o iniciar sesión en ella en ese equipo.
- **URL o ruta** (terminal) o **Pegar una URL** (navegador): introduce una URL de Git,
  `owner/repository` o la ruta de un repositorio local existente. Las rutas locales pertenecen
  al equipo que ejecuta Mjolnir, no al teléfono ni al dispositivo del navegador.
- **Carpetas** (solo en el navegador): abre carpetas, sube un nivel y elige un repositorio
  de Git sin escribir su ruta. Estas carpetas también pertenecen al equipo
  que ejecuta Mjolnir. En el terminal, escribe la ruta en **URL o ruta**; se
  completan los nombres de las carpetas mientras escribes.
- **Nuevo** (terminal) o **Crear un nuevo repositorio de GitHub** (navegador): crea un
  repositorio que todavía no existe y empieza a trabajar en él.

### Empezar un proyecto desde cero

Introduce un nombre para el repositorio, o `owner/name` para crearlo en una
organización. Mjolnir lo crea con el inicio de sesión de GitHub CLI del equipo que
ejecuta Mjolnir, así que esa cuenta debe tener permiso para crear repositorios allí. El
repositorio es privado salvo que selecciones **Público**, y empieza con un README para
tener una rama predeterminada.

En un destino que se ejecuta directamente en una máquina, introduce el directorio del proyecto y
selecciona **Crear aquí un nuevo repositorio de GitHub**. Elige una carpeta que todavía no
exista; Mjolnir clona en ella el nuevo repositorio. Deja el nombre vacío para usar
el de la carpeta. Por SSH, la clonación usa el Git propio de esa máquina, que necesita
una clave SSH o un ayudante de credenciales para GitHub; Mjolnir lo comprueba antes de
crear el repositorio.

Si el nombre ya está en uso, o si el repositorio se creó pero falló un paso
posterior, elige **Usar el repositorio existente** para continuar con él. Mjolnir nunca
elimina un repositorio.

### Elegir un proyecto existente

Elige un repositorio para pasar directamente a la revisión de la sesión. Mjolnir lo guarda
para la próxima vez. En el terminal, **Usar varios repositorios juntos** te permite
seleccionar varios proyectos. En el navegador, elige **Seleccionar varios repositorios**,
agrega repositorios desde GitHub, desde carpetas o desde una URL pegada, y luego elige **Usar el proyecto**.
El primer repositorio es el principal, donde empieza el agente; quitarlo convierte en principal al
siguiente repositorio. Las configuraciones existentes de varios repositorios siguen disponibles
como proyectos guardados. Edita `config.toml` para una disposición de repositorios personalizada.

**Proyectos** guarda el conjunto completo de repositorios, el repositorio principal y la disposición.
Un subdirectorio, un enlace simbólico, un árbol de trabajo vinculado y una URL de GitHub coincidente se resuelven al
mismo repositorio. La identidad sigue al remoto de fetch al que sigue la rama
predeterminada, así que cambiar de rama de funcionalidad o usar un remoto de push distinto no
cambia el proyecto. Seleccionar un único repositorio nunca agrega otros miembros de
un proyecto guardado más grande.

En la primera detección, Mjolnir lee los directorios de proyecto de las diez sesiones nativas
más recientes de cada directorio personal de harness configurado. No importa esas conversaciones.
Las aperturas posteriores de Proyectos o del selector de directorios simple se refrescan a partir de los nuevos registros
de sesión de Mjolnir. Se informa de los directorios no disponibles, los demás directorios personales continúan,
y **Reintentar la detección** reintenta los candidatos fallidos. La resolución local usa Git;
GitHub CLI solo sigue siendo necesaria para la integración existente de exploración y autenticación
de GitHub.

Las definiciones guardadas equivalentes se consolidan. Las sesiones existentes conservan sus
ID de repositorio aceptados, su disposición y su configuración de fetch/push, y su historial sigue
disponible mediante los ID de proyecto antiguos. Las disposiciones personalizadas y los repositorios
principales distintos siguen siendo proyectos guardados distintos.

Las sesiones aisladas empiezan en la rama predeterminada del remoto de fetch. Los commits locales
no publicados y los cambios del árbol de trabajo se excluyen; la revisión muestra el origen antes
del inicio. `git_ref` está obsoleto y se rechaza con indicaciones de migración.

Los entornos de ejecución bare funcionan de otra manera. Una nueva sesión bare selecciona un directorio absoluto
existente en lugar de un bundle configurado. Un directorio bare local puede ser una carpeta
simple; un directorio bare por SSH debe ser un proyecto de Git con commits. El directorio
seleccionado sigue siendo el directorio de trabajo de la sesión. El historial y la memoria
de una sesión respaldada por Git comparten la identidad del repositorio con un proyecto gestionado de un solo repositorio;
las carpetas locales simples usan su ruta canónica como identidad del proyecto.
La revisión final ofrece **Crear una copia de trabajo aislada**, activada de forma predeterminada para una
copia de trabajo principal y desactivada para un árbol de trabajo vinculado existente. Cuando está marcada,
Mjolnir crea un clon independiente específico de la sesión bajo `.mj/clones/` y
deja atrás los cambios del árbol de trabajo de origen. Cuando no está marcada, la sesión usa
directamente el directorio seleccionado. Consulta
[Destinos](/es/targets/#entornos-de-ejecución-bare).

## Repositorios de GitHub

Los miembros de GitHub clonan la rama predeterminada de su origen configurado. Para los repositorios HTTPS
privados, Mjolnir busca un token en `GH_TOKEN`, luego en `GITHUB_TOKEN` y luego en
la GitHub CLI autenticada. El token activo se inyecta en las sesiones gestionadas
no locales y se mantiene fuera de los puntos de control y de los archivos de recuperación.

Podman local, Docker, Podman por SSH, Docker por SSH, Apple container y Apple
Container en una máquina SSH mantienen todos una caché de objetos de Git de solo lectura en el
host del contenedor, en `~/.cache/mjolnir/git`. Mjolnir refresca un espejo bare,
crea una instantánea aislada por sesión con objetos inmutables enlazados con enlaces duros y
deja que el clon del destino tome objetos prestados de ella. Si la configuración de la caché no está disponible, el inicio recurre a un
clon normal por red.

La caché puede contener objetos de repositorios privados y se crea con
permisos solo para el usuario. Los espejos sin usar se eliminan pasados 30 días, y el conjunto
de espejos tiene un límite flexible de 20 GiB que expulsa primero los menos usados recientemente. Las instantáneas de sesión se eliminan
junto con sus contenedores.

## Rutas locales y remotos de red

Un miembro `local` de un bundle es una ruta del lado del controlador que se usa para resolver su configuración
de fetch y push en red. Mjolnir crea un clon independiente en el destino sobre
la rama predeterminada anunciada del remoto de fetch. El `origin` del destino conserva la URL de fetch y las
direcciones de push configuradas, incluido un repositorio de push separado cuando se define uno.

La copia de trabajo de origen nunca se monta ni se copia en el destino, y Mjolnir no
proporciona un servicio de Git respaldado por ella. Los commits no publicados, los cambios preparados,
los cambios sin preparar y los archivos sin seguimiento se quedan en el host. Si el origen no tiene ningún
remoto de red utilizable, la creación aislada falla antes del aprovisionamiento; una sesión local
sin aislamiento es la única excepción sin remoto. Suspender una sesión aislada guarda su
punto de control y no publica ninguna rama en la copia de trabajo del host. Las nuevas
sesiones respaldadas por red pueden reanudarse desde su punto de control guardado, incluido el trabajo
hecho después del clon.

Los destinos gestionados heredan una pequeña lista de permitidos de opciones útiles de Git del controlador,
incluidas la identidad, el comportamiento de pull/rebase, el estilo de conflictos, rerere y la poda.
Cada nuevo clon usa `push.default=current` para que un push normal publique su rama
de sesión en las direcciones de push configuradas. Los destinos no heredan configuración arbitraria
de Git ni asistentes de credenciales.

## Comportamiento con varias raíces

El repositorio principal es el `cwd` de la sesión. Los demás repositorios del bundle se
envían por ACP como directorios adicionales del espacio de trabajo, para que un harness capaz pueda
razonar sobre el conjunto sin fingir que los repositorios son un único árbol de Git.
Cada repositorio conserva su propio `.git`, su origin, su rama de sesión, su estado de cambios pendientes y su
material de archivo.

Muse Code ACP solo admite una raíz de espacio de trabajo. Combínalo con un
bundle de un solo repositorio o con un único directorio de proyecto bare, y no agregues
directorios adjuntos. Los otros siete harness compatibles, DSH incluido, aceptan
bundles con varias raíces.

Los directorios adjuntos no son miembros del bundle. Son recursos complementarios de cada sesión
que se seleccionan en el asistente de creación o de reanudación, no adquieren orígenes de Git
y tienen un comportamiento de copia en escritura o de instantánea específico de cada destino. Consulta
[Ciclo de vida de las sesiones](/es/sessions/) y [Destinos](/es/targets/).

## Memoria persistente del proyecto

Mjolnir proporciona a las sesiones nuevas un pequeño almacén de conocimiento persistente limitado al
proyecto. Se comparte entre los harness y las sesiones que se resuelven a la misma
identidad de proyecto:

- un repositorio de GitHub se identifica por el propietario y el repositorio en minúsculas;
- otro repositorio en red conserva la ruta de su servidor, que distingue mayúsculas de minúsculas;
- un repositorio sin remoto de red usa la raíz canónica de su repositorio,
  calificada por el host en el caso de los directorios SSH;
- los proyectos de un solo repositorio sin aislamiento y gestionados comparten la memoria del repositorio; y
- un proyecto de varios repositorios incluye su repositorio principal, sus miembros y su disposición,
  con independencia del orden de los miembros.

El nombre del espacio de trabajo no forma parte de esa identidad. Por tanto, dos espacios de trabajo que usan el mismo
proyecto comparten la memoria del proyecto; dos bundles diferentes no la comparten solo
porque sus nombres visibles coincidan.

### Qué ve el agente

Cada sesión recibe un directorio privado de memoria del proyecto en su perfil de harness
preparado. Claude Code usa su integración nativa de memoria del proyecto. Codex, Kimi
y Grok reciben el directorio como una raíz del espacio de trabajo con lectura y escritura y
usan sus propias herramientas de archivos para editarlo. Muse puede acceder a él directamente porque su
sandbox está desactivado. El contexto de inicio da a los agentes que no son Claude su ruta y
proporciona las primeras 200 líneas o 25 KiB de `MEMORY.md`, así que mantén ese índice breve
y enlaza desde él a documentos específicos. El servidor MCP `mj-memory` solo proporciona
herramientas de historial de sesiones y de procedencia del código.

Usa `list_sessions` para explorar el historial, `summarize_actions` para encontrar comandos recurrentes y `list_actions` para examinar ejemplos.

`search_history` busca de forma predeterminada en las sesiones de nivel superior indexadas de todos los proyectos,
no solo en la memoria persistente del proyecto actual. Usa SQLite FTS5 con
lematización de Porter; usa un `*` final para los prefijos. Pasa ID de sesión para acotar
la búsqueda. `read_session` amplía un resultado y recorre por páginas los mensajes indexados,
incluidos desplazamientos para los mensajes largos. Las instantáneas indexadas pueden ir por detrás de las sesiones activas;
las transcripciones de los subagentes no se indexan. Desactiva estas herramientas y la memoria del proyecto
para una sesión con `mj new --no-project-memory`.

Para cada archivo de memoria que no sea de Claude, guarda un hecho en un documento Markdown con
frontmatter para `name`, `description` y `metadata.type`. Agrega en `MEMORY.md` una referencia de una línea
a cada archivo. Actualiza una nota existente en lugar de
duplicarla, y elimina las notas incorrectas. Claude Code mantiene sus convenciones nativas
de memoria. Consulta [Limitaciones de los harness](/es/profiles/#limitaciones-de-los-harness).

Una sesión puede empezar sin nada de esto. `mj new --no-project-memory` (o
`"no_project_memory": true` en la API de creación de sesiones) no agrega contexto
de inicio, no prepara ningún directorio de memoria, desactiva la memoria automática de Claude Code y
omite las herramientas de historial de `mj-memory`. Los subagentes de la sesión heredan la
elección, y su memoria ni se lee de la copia canónica del proyecto ni se sincroniza con ella.
La elección se guarda con la sesión y se conserva al reanudar y al
mover. Las demás sesiones no se ven afectadas.

Para un bundle con varias raíces, el material de todo el bundle está en la raíz virtual y
el material específico de cada repositorio puede estar bajo `/roots/<repository-id>/`.
El contexto de inicio también indica al agente qué ID de repositorio corresponde a cada
raíz del espacio de trabajo.

### Escrituras, límites y sincronización

Los archivos de memoria del proyecto se sincronizan en los puntos de control y tienen estos límites:

- sin límite de tamaño para la instantánea de la memoria del proyecto; el protocolo de relay 44 y posteriores comprimen con gzip
  los árboles para la transferencia, dentro del límite de 8 MiB por trama del relay;
- 1024 bytes por ruta.

Los archivos vacíos, los componentes de ruta no seguros, los segmentos de ruta ocultos o reservados y
el recorrido de enlaces simbólicos no se sincronizan. Elimina un archivo de la réplica de la
sesión para quitarlo de la memoria del proyecto en el siguiente punto de control.

Cada sesión trabaja sobre una réplica privada. En los puntos de control, Mjolnir la combina
con la copia canónica del controlador mediante una fusión a tres bandas línea por línea.
Las adiciones y eliminaciones también se sincronizan. Cuando dos sesiones cambian las mismas líneas, un
modelo auxiliar disponible fusiona sus ediciones; si no hay ninguno disponible, gana la sesión
que se está fusionando. Mjolnir no crea una carpeta de conflictos.

La copia canónica está bajo:

```text
<MJ_DATA_DIR or platform data directory>/projects/<project-key>/memory/
```

La memoria es contexto de fondo, no el estado autoritativo del proyecto. Se indica a los agentes
que la verifiquen con el árbol de trabajo. No guardes allí credenciales ni otros
secretos; está disponible a propósito para todas las sesiones de ese proyecto
y se sincroniza en los puntos de control.

## Elegir el ámbito adecuado

Usa un espacio de trabajo para «¿qué sesiones y borradores quiero en esta vista?». Usa un
bundle para «¿qué repositorios forman este proyecto?». Usa la memoria del proyecto para
pequeños hechos duraderos que el agente deba llevar de una sesión a otra. Usa el propio
repositorio para el código fuente, los documentos de diseño y todo lo que deba estar bajo
control de versiones.
