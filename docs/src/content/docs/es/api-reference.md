---
title: Referencia de la API HTTP
description: Dirigir sesiones de Mjolnir desde otro programa con las rutas documentadas de /api/v1, la autenticación con token bearer y los subcomandos de mj construidos sobre ellas.
sourceHash: "0cfb2e6b0440"
---

El daemon de Mjolnir sirve una API HTTP documentada junto al visor web. Existe
para que otro programa —un agente orquestador, un script, un trabajo de CI—
pueda ejecutar una sesión como subagente: iniciarla con un prompt, bloquearse
hasta que termine el turno, leer un resultado estructurado, enviar el siguiente
prompt, paginar la transcripción y sacar el trabajo como un diff, un archivo,
una rama enviada con push o un bundle de git.

Los subcomandos de `mj` de la [referencia de la CLI](/es/cli-reference/#dirigir-una-sesión-desde-otro-agente)
son clientes ligeros de estas rutas. Úsalos cuando puedas; usa las rutas
directamente cuando quien llama no sea un shell.

El visor web comparte el enrutador `/api/v1` y usa una cookie del visor firmada.
Las rutas documentadas aquí son el contrato estable de la API.

## Encontrar la URL y el token

```console
mj api-info
```

Imprime la URL base y la versión del contrato. `mj api-token` imprime
explícitamente el token bearer para los clientes externos:

```text
base url   http://127.0.0.1:3765/api/v1
version    Mjolnir API 1
```

La API la sirve el listener del visor web, así que sigue la sección `[phone]`
de `config.toml`. De forma predeterminada, es una dirección de loopback
accesible solo desde esta máquina. Cuando la detección de Tailscale tiene éxito,
las mismas rutas también son accesibles por tu tailnet en la dirección
`https://…ts.net:PORT` que anuncia el visor. La API no se sirve cuando el visor
está desactivado; en ese caso `mj api-info` lo indica, y `mj daemon status`
informa del estado del visor.

## Autenticarse

Envía el token como token bearer:

```console
curl -sS -H "Authorization: Bearer $(mj api-token)" \
  http://127.0.0.1:3765/api/v1/sessions
```

- El archivo del token se crea con el modo 0600 cuando el visor se inicia por
  primera vez, y sobrevive a los reinicios del daemon.
- Elimina el archivo y reinicia el daemon para rotar el token. El token antiguo
  deja de funcionar de inmediato; no cambia nada más.
- Un navegador que ya ha iniciado sesión en el visor puede llamar a estas rutas
  con su cookie de sesión del visor en su lugar, que es como una página servida
  por el visor puede llegar a ellas sin un segundo secreto.

Sin ninguna de las dos credenciales, todas las rutas responden `401` con el
cuerpo de error habitual.

## Cabecera de versión

Todas las respuestas, incluidas las `401`, llevan:

```text
Mj-Api-Version: 1
Cache-Control: no-store
```

Comprueba la cabecera antes de analizar un cuerpo. Una respuesta sin ella no
procede de esta API; una respuesta que indica otra versión principal habla un
contrato que tu cliente no conoce. `mj` rechaza ambas.

## Errores

Un fallo es un objeto JSON con una frase en `error`:

```json
{ "error": "this session cannot take a prompt right now" }
```

Algunos rechazos también llevan un `code` que indica el motivo, para que un
cliente pueda agregar un consejo adaptado a su propia interfaz. La frase no
nombra ninguna interfaz. Por ejemplo, `subagent_choice_unavailable` significa que
una sesión nueva pidió un modelo o un esfuerzo de subagente global por tipo de
tarea que no ofrece ningún perfil activado.

| Estado | Significado |
| --- | --- |
| `400` | La solicitud estaba mal formada: un prompt vacío, un tiempo de espera fuera de 1–3600 segundos, una ruta de archivo absoluta o que contiene `..`. |
| `401` | No hay token bearer ni una cookie del visor válida. |
| `404` | No existe esa sesión, o no hay ninguna transcripción registrada para ella. |
| `409` | La sesión no puede hacer esto ahora: no tiene capacidad de prompt, no tiene destino activo, todavía hay un turno en ejecución, no hay commits que empaquetar en un bundle, no hay base registrada para un diff, no hay ningún remoto de push configurado. |
| `500` | Se intentó la operación y falló. El mensaje indica qué falló. |
| `503` | El daemon se está deteniendo, o el controlador no acepta acciones. |

Los mensajes están escritos para ti, el dueño del daemon, y nombran perfiles,
destinos y errores de git reales. Trátalos como diagnósticos, no como cadenas
con las que comparar.

Las rutas de Configuración de la interfaz web y las rutas `/viewer` (los datos de inicio de sesión del teléfono, el dictado y el terminal de la aplicación de escritorio) requieren una cookie de sesión del visor autenticada; el token bearer del agente no da acceso a ellas. Las rutas del terminal y del tablero son interfaces de cliente internas privadas. Algunas rutas de borradores y recibos del enrutador bearer requieren además la autenticación del terminal, como se indica más abajo.

## Rutas

### Obtener un token de instalación de la GitHub App

```text
GET /api/v1/github-token?owner=acme
GET /api/v1/github-token?repo=acme/project&repo=acme/tools
```

El cliente autenticado del daemon recibe un token de instalación válido en ese
momento para la GitHub App configurada. Un propietario selecciona su instalación
y devuelve un token válido para toda la instalación. Los valores
`repo=OWNER/NAME` repetidos descubren una instalación y limitan el token a esos
repositorios. La respuesta es `{ "token": "..." }`; trátala como un secreto y
nunca la registres ni la guardes. La ruta devuelve un error cuando no hay
ninguna App configurada.
El comando [`mj github-token`](/es/cli-reference/#token-de-la-github-app) envuelve esta
ruta.

### Listar los espacios de trabajo

```text
GET /api/v1/workspaces
```

```json
{
  "workspaces": [
    {
      "id": "workspace-1",
      "name": "Release work",
      "created_at": "2026-09-11T07:00:00Z",
      "last_opened_at": "2026-09-17T09:12:03Z",
      "session_count": 2
    }
  ]
}
```

Primero los abiertos más recientemente, que es el orden que usan las pestañas
de espacios de trabajo del terminal. Una instancia nueva responde con una lista
vacía.

### Crear un espacio de trabajo

```text
POST /api/v1/workspaces
{"name": "Release work"}
```

```json
{
  "workspace": {
    "id": "workspace-1",
    "name": "Release work",
    "created_at": "2026-09-17T09:12:03Z",
    "last_opened_at": "2026-09-17T09:12:03Z",
    "session_count": 0
  }
}
```

El nombre es la identidad: se recortan sus espacios, debe tener entre 1 y 64
caracteres sin caracteres de control y es único sin distinguir mayúsculas de
minúsculas. Indicar un espacio de trabajo que ya existe devuelve ese espacio de
trabajo en lugar de crear un segundo, así que un script puede llamar a esto
antes de cada ejecución. Un nombre inutilizable devuelve **400**.

### Listar las sesiones

```text
GET /api/v1/sessions
```

La lista incluye de forma predeterminada las sesiones de nivel superior y los
subagentes, lo que conserva el comportamiento original de la API. Pasa
`?all=false` para listar solo las sesiones de nivel superior o `?all=true` para
pedir explícitamente todas las sesiones. La CLI usa `all=false` de forma
predeterminada; `mj sessions --all` incluye los subagentes.

```json
{
  "sessions": [
    {
      "id": "session-1",
      "workspace_id": "workspace-1",
      "title": "add a README line",
      "harness_kind": "claude",
      "profile_id": "profile-1",
      "target_id": "target-1",
      "bundle_id": "bundle-1",
      "state": "Running",
      "lifecycle": "live",
      "chat_phase": "idle",
      "is_idle": true,
      "has_error": false,
      "created_at": "2026-09-11T07:00:00Z",
      "updated_at": "2026-09-11T07:04:21Z"
    }
  ]
}
```

`lifecycle` es uno de `live`, `starting`, `suspending`, `suspended`, `failed`.
`chat_phase` es uno de `idle`, `running`, `closing`, `closed`.

El detalle de la sesión y la sesión incluida en las respuestas de espera también
incluyen un `background_work` opcional a partir de la instantánea actual del
worker conectado. Su campo `known` es `true` cuando el estado en segundo plano
está sincronizado, `false` cuando todavía no lo está y `null` cuando el worker
no informa de esta capacidad. `tasks` contiene los registros de tareas conocidos
(`id`, `started_at_ms`, `command`, `can_stop`). El campo completo se omite cuando
no hay ninguna instantánea conectada disponible.

Todas las respuestas de sesión también incluyen `background_tasks` a partir de
la proyección actual del daemon. Cada registro tiene `id`, `command`,
`started_at_ms` y `can_stop`. Trata los ID como opacos al solicitar una
detención.

```text
POST /api/v1/sessions/{session_id}/background-tasks/stop
```

Envía `{"background_task_id":"<opaque task id>"}`. El daemon valida que la
tarea sigue presente y se puede detener, luego espera la confirmación del worker
y responde **202** sin cuerpo. Una tarea que ha terminado o que no se puede
detener devuelve **409**; un worker no disponible devuelve **503**; un fallo del
proveedor al detenerla devuelve **500**. Vuelve a examinar la sesión para
confirmar que la tarea terminó.

Un prompt terminado o una fase de chat inactiva no demuestran que las tareas en
segundo plano hayan terminado. Para Kimi, un punto de control rutinario requiere
`known: true` y una lista de tareas vacía, además de los requisitos previos
normales del punto de control. Una exportación de bundle aplazada devuelve
**409** con el requisito previo que la bloqueó; los fallos reales del punto de
control devuelven **500**. Reintenta después de que el estado se sincronice y
las tareas terminen. La falta de compatibilidad en el worker requiere un worker
actualizado; no deduzcas que es seguro solo porque la lista esté vacía.


### Obtener una sesión

```text
GET /api/v1/sessions/{session_id}
```

El mismo objeto, más `last_turn_outcome` cuando ha terminado un prompt en ella:

```json
{
  "id": "session-1",
  "last_turn_outcome": {
    "command_id": "api-7f3c",
    "accepted_ordinal": 42,
    "turn_start_position": 43,
    "completed_ordinal": 61,
    "completed_at_ms": 1788000000000,
    "outcome": { "kind": "completed", "stop_reason": "end_turn" }
  }
}
```

`outcome.kind` es `completed` con un `stop_reason`, `rejected` con un `message`,
o `interrupted` con un `message`. Este campo conserva las pruebas en bruto del
harness: `completed` significa que el harness respondió, y su `stop_reason`
puede indicar un fallo. Usa `mj wait` o el resultado normalizado del evento
`turn_ended` para determinar el éxito. La ruta de la lista omite el campo: se
construye a partir de la proyección del tablero, que no lleva la identidad del
turno.

### Listar las opciones de inicio

```text
GET /api/v1/options
```

```json
{
  "revision": 1790192456730219,
  "profiles": [{ "id": "codex", "harness": "codex" }],
  "targets": [
    {
      "id": "localhost",
      "kind": "local-bare",
      "requires_project_directory": true,
      "availability": "ready",
      "host": "local"
    },
    {
      "id": "docker",
      "kind": "local-docker",
      "requires_project_directory": false,
      "availability": "ready",
      "host": "local"
    }
  ],
  "bundles": [
    {
      "id": "fixture",
      "primary_repository": "fixture",
      "repositories": [{ "id": "fixture", "destination": "fixture" }]
    }
  ],
  "hosts": [
    {
      "id": "local",
      "label": "local",
      "targets": ["docker", "localhost"],
      "stale": false,
      "refreshing": false,
      "has_error": false
    }
  ],
  "default": { "profile_id": "codex", "target_id": "localhost" }
}
```

Esta ruta lista los perfiles, los destinos y los bundles que puede usar una
sesión nueva, sin leer `config.toml`. Nunca falla.

- `revision` identifica la configuración de la que proceden las listas. Dos
  respuestas con la misma revisión describen la misma configuración.
- `profiles[].harness` es el tipo de harness, como `codex` o `claude`.
- `targets[].requires_project_directory` es `true` cuando el destino necesita un
  directorio existente (`project_directory` al crear) en lugar de un bundle.
  Solo los destinos bare por SSH requieren que ese directorio sea un proyecto
  Git.
- `targets[].availability` es `ready` (la última comprobación tuvo éxito),
  `stale` (la lectura es antigua), `unavailable` (la última comprobación falló) o
  `unknown` (todavía no hay comprobación, lo normal justo después del inicio). Un
  destino local de Podman, Docker o Apple container también es `unavailable`
  cuando falta su motor o no responde, tal como lo notifican `mj doctor` y el
  tablero. Un destino `unavailable` puede llevar `unavailable_reason`, una frase
  para una persona.
- `bundles[].repositories[].github` contiene una URL de Git guardada o una forma
  abreviada de GitHub.
- `hosts` tiene una entrada por cada host que ha notificado su capacidad. Se
  omite cuando está vacío.
- `default` es el perfil y el destino que usa una solicitud de creación cuando
  no indica ninguno. Se omite cuando no se ha guardado ningún valor
  predeterminado.

La respuesta no contiene credenciales, directorios personales de harness, hosts
ni claves SSH, entornos de contenedor, detalles de AWS ni rutas del
controlador.

### Crear una sesión

```text
POST /api/v1/sessions
```

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost",
  "bundle_id": "bundle-1",
  "project_directory": "/home/you/project",
  "branch": "main",
  "base": "origin/main",
  "title": "add a README line",
  "model": "<model-id-from-profile-config>",
  "effort": "high",
  "prompt": "add a README line"
}
```

Cuando se omiten, `profile_id` y `target_id` siguen el valor predeterminado
guardado de [`GET /api/v1/options`](#listar-las-opciones-de-inicio) o la
única opción admisible. Un destino bare necesita `project_directory` en su
propio host. Un destino aislado necesita un `bundle_id` o un
`project_directory` en el host controlador. Con solo un directorio, un
inicio aislado encuentra o crea un bundle a partir de la URL de fetch de
`origin` o del único remoto de la copia de trabajo.

Las sesiones iniciadas a través de esta ruta no cambian el valor predeterminado
guardado, la opción de subagente recordada ni lo que preselecciona a
continuación un formulario de nueva sesión. Solo los inicios interactivos
(el tablero, `mj go`, `mj simple` y el formulario web o del teléfono) recuerdan
las opciones. `mj acp`, los subagentes y las restauraciones de archivos no lo
hacen.

Cuando se indica `model` sin `profile_id`, Mjolnir comprueba todos los perfiles
activados y utilizables y elige el que ofrece exactamente ese modelo y, cuando
se indica, exactamente ese esfuerzo. Los ordena por el margen de cuota ajustado
al reinicio de cada ventana y usa el perfil predeterminado guardado para
deshacer los empates. Un perfil que está dentro de una ventana de cuota de cinco
horas va después de la cuota incluida sin ella y de los perfiles cuya cuota se
desconoce, pero antes de los créditos de pago y de los perfiles con precio por
uso, que facturan cada solicitud; un perfil sin ninguna ventana de cinco horas en
curso se clasifica como cualquier otra suscripción. Una suscripción de la que se
sabe que ha agotado la cuota para el modelo va la última. Si ningún perfil
configurado admite esa selección, la solicitud falla sin cambiar el modelo ni el
esfuerzo pedidos. Indicar a la vez
`profile_id` y `model` fija el perfil y valida en él el modelo y el
esfuerzo.

Cuatro campos eligen dónde empieza la sesión:

- `at`: un ID de objeto de commit completo en el que iniciar el espacio de
  trabajo. Antes del primer prompt, se hace checkout del repositorio principal
  del bundle en ese commit. HEAD queda separado salvo que se indique `branch`.
  Requiere `bundle_id`.
- `branch`: con `at`, el nombre de una rama local nueva creada en ese commit.
  Sin `at`, la rama existente de la que se hace checkout en un clon aislado; si
  no, se usa la predeterminada del remoto.
- `base`: la revisión de Git con la que compara `mj diff`, cuando no es `at`.
  Su valor predeterminado es `at`. No mueve la copia de trabajo. Una sesión de
  bundle la resuelve en el clon nuevo, así que indica un SHA de commit, una
  etiqueta u `origin/<branch>`. Para el árbol de trabajo gestionado de un
  proyecto sin aislamiento sin `at`, el árbol de trabajo también empieza aquí.
- `no_later_history`: con `at`, dar al espacio de trabajo solo `at`, `base` y
  sus antecesores. Consulta [Empezar sin el historial posterior](#empezar-sin-el-historial-posterior).

Para iniciar una sesión de bundle en un commit exacto sobre una rama privada
nueva:

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "branch": "town/run-123"
}
```

`at` siempre se aplica al repositorio principal del bundle (su `primary_repo`
configurado). Los demás repositorios del bundle empiezan en los valores
predeterminados de su remoto. `at` debe ser un ID de objeto de commit completo,
no una rama, una etiqueta, un SHA abreviado ni una expresión de revisión.
Mjolnir obtiene el objeto exacto de origin si hace falta y rechaza un commit no
disponible. Una rama remota que se mueve no puede cambiar la revisión
seleccionada.

Con `at`, `branch` crea una rama local nueva sin upstream. La preparación nunca
hace push ni modifica la copia de trabajo de origen. Las ramas existentes, los
espacios de trabajo con cambios y las selecciones no válidas fallan de forma
visible. `at` no se puede combinar con `project_directory` solo ni con
`create_managed_worktree: false`.

### Empezar sin el historial posterior

Establece `no_later_history: true` con `at` cuando el agente no deba ver los
commits hechos después de `at`, por ejemplo para revisar una pull request tal
como estaba:

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "base": "89abcdef0123456789abcdef0123456789abcdef",
  "branch": "review/pr-670",
  "no_later_history": true
}
```

El espacio de trabajo no es un clon. Mjolnir ejecuta `git init`, obtiene `at` y
`base` por su ID de objeto, lo que trae todo su historial y nada posterior, y
hace checkout de `at`. Después, el espacio de trabajo contiene:

- el historial completo hasta `at` y `base`: ambos commits y todos los commits,
  árboles y blobs antecesores, con sus ID de objeto reales. No es superficial. No hace falta que `base` sea un antecesor de `at`; se conserva como la ref
  `refs/mj/base`.
- la `branch` que indicaste, o un HEAD separado.
- ningún remoto `origin`, ninguna rama de seguimiento remoto, ninguna etiqueta
  ni ninguna otra ref.

En los destinos de contenedor con un repositorio de GitHub, la caché de clones
no monta su espejo. Monta un bundle de Git que contiene solo ese mismo historial,
y el espacio de trabajo obtiene de él. En los demás casos, el espacio de trabajo
obtiene de la red.

Requisitos:

- Hay que indicar `at`, y `base`, si se indica, debe ser un ID de objeto de
  commit completo. No hay ramas remotas ni etiquetas con las que resolver un
  nombre.
- El bundle debe tener un solo repositorio. Los demás empezarían con todo su
  historial.

La reanudación y el traslado mantienen el límite. Cuando restauran el espacio de trabajo a
partir de un punto de control, lo reconstruyen a partir del mismo historial más
los propios commits, ramas, stashes y cambios en archivos con seguimiento de la
sesión. Los archivos sin seguimiento no se conservan, incluida la parte sin
seguimiento de un stash `git stash -u`, así que prepara o copia antes los
archivos nuevos. Un traslado que conserva el espacio de trabajo existente
conserva todo lo que contiene. Antes de que el agente vuelva a empezar, Mjolnir
elimina todos los remotos de Git del espacio de trabajo, incluido uno que haya
agregado el agente. Luego comprueba que no queden ramas de seguimiento remoto ni
etiquetas, y la reanudación o el traslado fallan si encuentra alguna, incluida
una etiqueta que haya creado el agente. Otros límites:

- En un destino bare local, la sesión conserva su propio espacio de trabajo.
  Nunca se coloca en una copia de trabajo del host.
- La sesión no se puede suspender ni mover mientras el espacio de trabajo tenga
  submódulos de Git inicializados. Mjolnir se niega a guardar el punto de
  control, porque restaurarlos necesitaría el historial posterior.
- No puedes exportar trabajo desde el punto de control de una sesión suspendida,
  porque reconstruir el espacio de trabajo en otro lugar necesitaría el historial
  posterior. Reanuda la sesión y exporta desde ahí.

A qué puede seguir accediendo el agente: esto limita el historial de Git del
espacio de trabajo. No es un sandbox de red. El agente todavía puede ejecutar
`git fetch <url>`, llamar a la API de GitHub o a `gh`, o leer la web, y
cualquiera de esas cosas puede mostrar trabajo posterior. Para dar a propósito
al agente una revisión posterior, pídele que ejecute
`git fetch --no-tags <url> <sha>`. Eso obtiene solo el commit y sus
antecesores. Los directorios que adjuntas con `additional_mounts` no se
comprueban.

`subagents` establece la política de delegación de la sesión:

```json
{"subagents": {"mode": "mjolnir"}}
```

Elige `native` para la delegación del harness, `mjolnir` para hijos gestionados
por Mjolnir o `none` para desactivar la delegación. Cuando se omite, Mjolnir es
el valor predeterminado. Si no está configurada o no está disponible, la sesión
usa `native` donde se admite y `none` en Antigravity. La respuesta incluye un
`notice` que describe la alternativa aplicada. Un perfil de Antigravity con nombre rechaza una opción `native` explícita. Una política de Mjolnir explícita, incluida una con `"orchestrators": true`, requiere que la
delegación de Mjolnir esté disponible. La delegación de Mjolnir admite sesiones
principales de Claude, Codex, DSH, OpenCode y Antigravity, y requiere una opción
sencilla, ya sea global o un reemplazo por sesión. Una opción sutil es opcional.

```json
{"subagents": {"mode": "mjolnir", "subtle": {"model": "gpt-6-luna", "effort": "max"}}}
```

`straightforward` y `subtle` reemplazan de forma independiente esas opciones de
tarea; un tipo omitido usa su opción global. Una sesión puede reemplazar un tipo
y usar la configuración global para el otro. Omite `effort` para usar el valor
predeterminado del harness; `adaptive` no es válido. El modelo y el esfuerzo
seleccionados deben estar disponibles en los perfiles activados.
Cuando la delegación de Mjolnir es necesaria y no está disponible, la respuesta
es `422` con el código `subagent_choice_unavailable`.
El traslado puede cambiar explícitamente la política; omitirla la conserva. Las
políticas `none` heredadas y las sesiones hijas siguen siendo legibles. Los
valores predeterminados por perfil se ignoran.

`oracle_choice` (`{"model": "...", "effort": "..."}`) permite reemplazar
opcionalmente el modelo del oráculo de solo lectura de la sesión al crear y al
mover. Cuando `[subagents].oracle` está configurado, todas las sesiones que
poseen un espacio de trabajo reciben automáticamente el oráculo. Al mover, si se
omite, se conserva el reemplazo del modelo de la sesión.

`POST /api/v1/sessions/{session_id}/subagents` inicia un hijo con `task_name` e
`instructions`. El `task_type` opcional es `straightforward` o `subtle`; si se
omite, se usa el tipo sencillo para los llamadores antiguos. `subtle` falla con
`409` cuando la sesión no tiene ninguna opción sutil. `working_directory` es
opcional. El daemon resuelve el reemplazo de la sesión o la opción de tarea
global y selecciona por cuota un perfil activado. La creación de hijos ya no acepta reemplazos de `profile_id`, `model` ni
`effort`. Sin un reemplazo de sesión, si las opciones globales dejan de estar configuradas, la creación falla
con un mensaje que indica la sección de configuración que falta y la opción de
la CLI correspondiente.

`review` establece el modo de revisión de la sesión, en lugar de `[review]`
para esta sesión:

```json
{"review": {"mode": "push"}}
{"review": {"mode": "off"}}
```

`review.mode` acepta `off` o `push`; `turn` se rechaza. El campo opcional
`reviewers` establece las opciones de revisor. `off` desactiva la revisión para
la sesión. Cuando se omite `review`, la sesión sigue la configuración global de
revisores. Consulta la
[configuración por sesión](/es/turn-review/#configuración-por-sesión).

`no_project_memory` (booleano, `false` de forma predeterminada) inicia la sesión
sin memoria del proyecto: no se agrega nada de la memoria del proyecto del
espacio de trabajo al contexto del agente, no se ofrece al harness ningún
directorio de memoria y los subagentes de la sesión tampoco reciben ninguna.
Tampoco se ofrecen las herramientas de historial de `mj-memory`. La elección se
guarda con la sesión y se conserva al reanudar y al mover.

`no_github_events` (booleano, `false` de forma predeterminada) impide que el
observador de GitHub registre la sesión como destino de entrega. Los subagentes
heredan la opción. Este es el único efecto de la opción. El `[github.watch] enabled` global controla la producción de eventos de GitHub con independencia de `[jev]`.

En un destino de contenedor, la sesión obtiene el mismo límite de CPU y memoria
que selecciona el formulario de creación del visor: el último tamaño elegido
para ese host o, si no, 4 CPU y 8 GiB. Los contenedores nuevos necesitan al
menos 2 CPU y 4 GiB. `cpus` y `memory_bytes` reemplazan cualquiera de los dos:

```json
{"remember_container_size": true, "cpus": 16, "memory_bytes": 68719476736}
```

Un tamaño superior a los totales notificados del host responde `400`, igual que
cualquiera de los dos campos en un destino que no es un destino de contenedor.
La sobreasignación de CPU se admite con una advertencia. La sobreasignación de
RAM también se admite para Docker y Podman, incluso en macOS. Solo los destinos
`container` de Apple rechazan la sobreasignación total de RAM o un presupuesto
de RAM no disponible o incompleto: sus VM no devuelven a macOS la memoria
liberada. Crear, reanudar y mover comparten esta política.
Una advertencia de creación se devuelve en el campo opcional `notice`. `remember_container_size` (booleano, `false` de forma predeterminada) guarda el
tamaño seleccionado como predeterminado para ese host físico sin cambiar los
valores predeterminados guardados de perfil, destino, inicio reciente ni
subagente.

Los valores de política heredados `all_models` y `single_model` se leen como
`mjolnir`; los selectores de modelo y de esfuerzo heredados se ignoran. Esto
también se aplica a las políticas registradas al reanudar y en un traslado sin
reemplazo de política.

La creación de una sesión sigue devolviendo su ID antes de que termine la
preparación. Espera a que esté lista o examina el fallo de la sesión antes de
enviarle un prompt. Que esté lista garantiza que la preparación verificó el
commit, la rama y el árbol de trabajo limpio seleccionados.
Los recibos de sesión notifican la selección inicial inmutable como `at`,
`branch` y `base`, los mismos nombres que usa la solicitud, junto con los ID de
la sesión y del bundle. `base` se lee como `at` cuando no se indicó otra base.
Una sesión iniciada sin el historial posterior también notifica
`no_later_history: true`. Durante el aprovisionamiento, estos valores registran
la intención, no el trabajo completado.
Después de enviar un prompt o de reanudar un punto de control, la copia de
trabajo actual puede diferir: usa los metadatos del repositorio del endpoint de
diff para examinarla. La reanudación conserva el trabajo guardado en lugar de
volver a la selección original.

Reutiliza los mismos ID de bundle y de espacio de trabajo para envíos
sucesivos; cada envío obtiene su propia copia de trabajo de sesión. Una
preparación interrumpida conserva su sesión y su resultado de fallo. Reintentar
la preparación solo puede continuar la misma selección en una copia de trabajo
sin cambios; se niega a sobrescribir trabajo. La limpieza sigue la suspensión o
la destrucción normales de la sesión y la política de salida de ACP. Repetir la
creación por HTTP crea una sesión nueva en lugar de reintentar la anterior.

Todo lo demás es opcional. `idempotency_key` ya no
se acepta: una solicitud que todavía lo lleva se rechaza como campo
desconocido.

```json
{ "session_id": "session-1", "turn_id": null }
```

La respuesta es `201` en cuanto el controlador ha publicado un id.
**`turn_id` es null al crear**: aprovisionar un destino lleva minutos, así que
el primer prompt se envía en segundo plano una vez que el harness está listo,
después de aplicar `model` y `effort`. Una espera en la sesión sin `turn_id` no
responde antes de que haya terminado ese primer turno, y luego espera a que la
sesión se asiente.

### Enviar un prompt

```text
POST /api/v1/sessions/{session_id}/prompt
```

```json
{ "text": "now add a test" }
```

```json
{ "turn_id": 57 }
```

La respuesta es `202`: el prompt se aceptó, no se terminó. `turn_id` es el
ordinal de aceptación del relay, y es lo que acepta `wait`. Una sesión que
todavía se está iniciando retiene el prompt hasta 60 segundos y lo acepta en
cuanto se conecta su worker. Un `interrupt-turn` enviado durante esa retención
retira el prompt: responde `409` y nunca se convierte en un turno. Cualquier otra
sesión que no pueda aceptar un prompt en ese momento responde `409`.

Para las operaciones de recuperación, indica un `command_id` opcional (también
disponible como `mj prompt --command-id ID` y `mj message --command-id ID`).
Reintentar el mismo comando con el mismo ID
devuelve su ordinal de aceptación del relay original. Mantén el cuerpo sin
cambios; usa un ID nuevo para un comando distinto. Los clientes normales pueden
omitirlo.

### Enviar un mensaje de sesión

```text
POST /api/v1/sessions/{session_id}/message
```

```json
{
  "request_id": "message-1",
  "text": "Please check the retry path.",
  "sender_session_id": "sender-session-1"
}
```

`sender_session_id` es opcional. La CLI lo establece a partir de `MJ_SESSION_ID`
cuando está presente.

Sin `sender_session_id`, el mensaje es del usuario, y el daemon lo envía como el
prompt del usuario, exactamente como hace `POST /sessions/{id}/prompt`: una
sesión que todavía se está iniciando lo retiene, una sesión ocupada lo incorpora
al turno en curso o lo pone en cola, y se aplican los mismos rechazos.
`request_id` es el ID de comando del prompt, así que reintentar con el mismo
`request_id` devuelve el mismo turno en lugar de enviar un segundo prompt.
`{session_id}` puede ser un ID completo o un prefijo hexadecimal único de al
menos 8 caracteres. La respuesta es `202` con el `session_id` completo,
`via: "turn"` y el `turn_id` que acepta `wait`.

Con `sender_session_id`, el daemon requiere que el remitente sea una sesión de
nivel superior existente. Un llamador local autenticado puede declarar el ID de
otra sesión de nivel superior. La respuesta es `202` con `session_id`, `via`
(`mailbox`, `turn` o `queued`) y un `turn_id` opcional. Una sesión que todavía se
está iniciando acepta el mensaje y responde con `via: "queued"` hasta que termina
el inicio. Si el inicio falla, se informa al remitente de que el mensaje no se
entregó. La entrega de mensajes rechaza un destinatario desconocido, destruido,
detenido, la propia sesión o el subagente de otra sesión. Un mensaje de buzón
entre pares despierta a un destinatario inactivo; los workers con un protocolo
de relay anterior al 36 reciben un turno en cola con la misma etiqueta de
remitente y la misma instrucción para responder.

Escribir `/clear` borra la conversación nativa en la misma sesión y copia de
trabajo. Su aceptación no es su finalización: observa el evento
`command_ended` y el separador de contexto en la transcripción antes de enviar
la nueva tarea. Un borrado rechazado o fallido no autoriza a restablecer la
copia de trabajo.

### Cancelar los prompts en cola

```text
POST /api/v1/sessions/{session_id}/queued-prompts/clear
```

```json
{ "command_id": "cancel-obsolete-input-1" }
```

El ID es opcional. Esto devuelve `202` con el `turn_id` de aceptación del relay,
cancela la entrada en cola y conserva el turno activo y el entorno. La CLI es
`mj clear-queue --session ID [--command-id ID] --json`. Interrumpe por separado
un turno activo cuando haga falta.

### Esperar un turno

```text
POST /api/v1/sessions/{session_id}/wait
```

```json
{ "turn_id": 57, "timeout_secs": 600 }
```

Ambos campos son opcionales. `timeout_secs` vale 600 de forma predeterminada y
no puede superar 3600. Las dos formas responden a preguntas distintas.

- **Con `turn_id`, la espera responde cuando ese turno ha terminado**, e indica
  cómo. El turno ha terminado una vez que el worker ha dejado de trabajar en ese
  prompt: sigue esperando mientras el worker está a punto de reenviar la misma
  solicitud (un reintento del servidor, que responde por el turno cuando
  termina), mientras Jev todavía está leyendo la respuesta y mientras un
  subagente hijo todavía debe su informe. No espera a nada que empiece trabajo
  nuevo: un turno que el agente inicia por su cuenta, trabajo en segundo plano,
  una continuación esperada, un prompt posterior o un objetivo. Para saber cuándo terminó el turno de tu prompt, pasa su
  `turn_id` o usa `mj prompt`.
- **Sin `turn_id`, la espera responde cuando la sesión se asienta**: el estado
  de actividad del worker es inactivo (el mismo estado que el tablero muestra
  como inactivo), no hay nada en cola, la sesión puede aceptar un prompt y un
  primer prompt entregado al crearla ha terminado. Eso incluye los turnos que el
  agente inicia por su cuenta, así que esta forma puede esperar mucho después de
  que terminara el turno de tu prompt. Luego informa de cómo terminó el último
  turno; una sesión sin ningún turno responde `finished` de inmediato.

Una sesión conserva solo el resultado de su último turno, así que una espera del
turno 57 que responde tarde puede describir el turno 61; `turn_id` indica a qué
turno se refiere la respuesta, y `requested_turn_id` repite el que pediste. Los
prompts en cola son la razón por la que importa el id explícito: sin él, el
resultado de un prompt anterior podría responder por uno posterior.

`wait` informa de cómo terminó el turno indicado, y nada más. Un error que la
sesión registró para alguna acción anterior sin relación no hace fallar el turno
por el que preguntaste; la espera continúa hasta que ese turno termina
realmente.

Cuando la sesión no está inactiva en el momento en que responde la espera,
`next` lleva el estado de actividad del worker, el mismo objeto que
`activity_state` en una sesión, por ejemplo
`"next": { "state": "background", "started_at_ms": 1788000000000 }` después de
un turno que dejó una compilación en ejecución. Está ausente cuando la sesión
está inactiva.

```json
{
  "outcome": "finished",
  "stop_reason": "end_turn",
  "final_message": "I added the line and ran the tests.",
  "turn_id": 57,
  "turn_number": 3,
  "elapsed_ms": 42318,
  "tool_calls": 6,
  "relay": { "state": "connected" },
  "session": { "id": "session-1" }
}
```

Para `mj wait --json` y `mj prompt --json`, stdout contiene la respuesta JSON
incluso cuando el comando sale sin éxito. `finished` e `input_required` salen
con **0**. `timeout`, `error`, `cancelled`, `quota_limit` y `stopped` salen con
**1**, con un diagnóstico en stderr. Un tiempo de espera agotado no cancela el
turno. Los fallos de transporte o de autenticación pueden no tener respuesta
JSON.

Conserva stdout antes de interpretar el estado de salida, por ejemplo:

```python
result = subprocess.run(
    ["mj", "wait", "--session", session_id, "--json"],
    capture_output=True, text=True, check=False,
)
if not result.stdout.strip():
    raise RuntimeError(result.stderr)
response = json.loads(result.stdout)
# Handle response["outcome"], including timeout, before deciding whether to retry.
```

| `outcome` | Qué ocurrió |
| --- | --- |
| `finished` | El turno terminó con normalidad. |
| `error` | El turno falló o se rechazó, la sesión no se pudo lanzar ni iniciar, o el harness dio un motivo de detención que Mjolnir no reconoce. `stop_reason` y `message` indican cuál. |
| `cancelled` | El turno se canceló o se interrumpió, que es lo que produce `interrupt-turn`. |
| `quota_limit` | La cuota de uso notificada está agotada, o Jev interpretó la respuesta como una detención por cuota. Cuando hay una recuperación de cuota registrada para el turno, `message` es su aviso, haya o no una reanudación programada: la reanudación es un turno nuevo. |
| `timeout` | El plazo venció con el turno todavía en ejecución. Vuelve a esperar con el mismo `turn_id`. |
| `stopped` | La sesión está suspendida o ha fallado, así que no puede terminar ningún turno en ella. `message` lleva el motivo registrado por la propia sesión cuando lo tiene, como una reanudación que falló. |

- `turn_number` es la posición, empezando en uno, de este turno en la
  conversación, y `elapsed_ms` es lo que tardó desde su primer elemento hasta su
  último cambio. Ambos están ausentes cuando la espera terminó sin un turno
  terminado. `tool_calls` es el número de llamadas a herramientas que hizo el
  turno, ausente en el mismo caso.
- `final_message` es el último mensaje del agente en el turno, convertido en
  texto plano.
- `diagnostic`, cuando está disponible, conserva el `message` del fallo del
  proveedor, el `code` opcional, `http_status` y el `reset_at` que proporciona el
  proveedor. La misma explicación aparece en `message`; el detalle de la sesión
  expone `last_turn_diagnostic`. Los detalles del diagnóstico persisten con el
  turno y con su evento de finalización.
- **Agotar la cuota de uso no programa un reintento.** Un límite de uso de Kimi
  reconocido devuelve `quota_limit` con el motivo de detención `QuotaLimit`.
  Quien llama decide cuándo enviar otro prompt. Un HTTP 403 o un error de
  autenticación por sí solos no bastan para clasificar un límite de cuota. El
  texto de reinicio no es un plazo de reintento inventado.
- **Un reintento del servidor mantiene la espera esperando.** Cuando el
  proveedor rechaza un turno y Jev considera que el fallo es transitorio, el
  worker prepara su propio reintento de ese turno y lo envía; responder en ese
  momento haría que tu siguiente prompt chocara con el reintento. La espera
  responde cuando termina el reintento, con el resultado y el `turn_id` del
  reintento. Si antes vence el plazo, la respuesta lleva
  `"capacity_retry": { "attempt": 2, "retry_at_ms": 1788000000000 }`. No envíes
  un prompt mientras ese campo esté presente.
- `relay` describe la vista en vivo que tiene el daemon de esta sesión, cuando un
  actor activo la mantiene:
  `{ "state": "unreachable", "detail": "ssh: connection refused" }`. `state` es
  `connected`, `disconnected` (conectándose, o entre intentos), `unreachable`,
  `target_missing` o `projection_integrity`; `detail` es la descripción propia
  del problema que da la vista. Está en todas las respuestas de espera y nunca
  cambia el resultado: es como un `timeout` distingue «el turno sigue
  trabajando» de «el daemon no puede ver el worker». Una sesión sin actor activo
  no lleva ningún campo `relay` en lugar de una lectura inventada.

### Leer la transcripción

```text
GET /api/v1/sessions/{session_id}/transcript?after_seq=0&limit=200
```

```json
{
  "session_id": "session-1",
  "latest_seq": 61,
  "execution": { "state": "idle" },
  "items": [
    {
      "stable_id": "item-12",
      "position": 43,
      "seq": 43,
      "role": "user",
      "text": "add a README line",
      "created_at_ms": 1788000000000,
      "last_changed_at_ms": 1788000000000,
      "body": { }
    }
  ]
}
```

Pagina por `seq`, no por `position`: un mensaje del agente que todavía se está
transmitiendo conserva su posición pero toma una `seq` nueva cada vez que crece
su contenido, así que pasar la `seq` más alta que hayas visto como el siguiente
`after_seq` te devuelve de nuevo el elemento actualizado en lugar de perderlo.
Una página cuya última `seq` es igual a `latest_seq` está al día. `limit` vale
200 de forma predeterminada y se limita a 1000.

`role` es una palabra estable —`user`, `agent`, `thought`, `tool`, `terminal`,
`plan`, `plan_proposal` o `system`— y `text` es el
elemento convertido en texto plano de la misma forma que lo hacen las demás
interfaces. `body` es el elemento guardado en bruto, con la forma que le dan el
harness y el tráfico ACP que hay detrás. **`body` no es estable**: léelo cuando
necesites una estructura que el texto no puede llevar, y cuenta con que su forma
cambie entre versiones de Mjolnir.

La transcripción se lee de la proyección duradera, así que responde igual
mientras la sesión se ejecuta y mucho después de que se suspendiera.

### Leer los mensajes anteriores

`GET /api/v1/sessions/{session_id}/history` devuelve hasta 128 elementos
guardados en orden cronológico como `{ "items": [{ "role": "agent", "text": "..." }],
"before": { "position": 123, "stable_id": "agent:123" }, "frontier": 456 }`.
La primera solicitud devuelve la página más reciente. Para la página anterior,
pasa tanto `before_position` como `before_id` a partir de `before`. Un `before`
null significa el principio de la conversación. El cursor es exclusivo y usa la
posición original del mensaje, así que los mensajes nuevos y las revisiones
durante la transmisión no desplazan las páginas.

El lector **Mensajes anteriores** del navegador y el lector **Ctrl+PgUp** del
terminal usan este historial duradero. Las vistas en vivo conservan los turnos
completos recientes; los puntos de control siguen conteniendo la conversación
completa.

### Suspender, destruir o interrumpir un turno

```text
POST /api/v1/sessions/{session_id}/suspend
POST /api/v1/sessions/{session_id}/destroy
POST /api/v1/sessions/{session_id}/interrupt-turn
```

Estos endpoints responden `202` cuando se aceptan. Destruir e interrumpir el
turno responden sin contenido; suspender responde con el cuerpo de abajo. La
aceptación no es la finalización: examina el ciclo de vida y el error de la
sesión, o usa `mj wait` para la suspensión. Una conversación inactiva por sí sola
no dice nada sobre la finalización del ciclo de vida.

Suspender guarda una copia de recuperación verificada antes de liberar el
entorno. Una vez verificada esa copia, detiene los subagentes de Mjolnir activos
de la sesión, sin una copia de recuperación propia, y suspende solo la sesión.
Una suspensión que falla antes de ese momento deja los subagentes en ejecución. Un subagente que no ha devuelto
su informe pierde el trabajo del que no ha informado. La respuesta indica
cuántos subagentes detiene la suspensión y advierte sobre esos:

```json
{
  "session_id": "0123abcd…",
  "stopped_subagents": 2,
  "subagents_not_handed_back": 1,
  "warning": "1 sub-agent has not handed back; suspending stops it"
}
```

`warning` se omite cuando todos los subagentes detenidos habían devuelto su
informe. El campo `acknowledge_active_subagents` que envían los clientes antiguos
se acepta y se ignora. Para un clon independiente cuya publicación no está
verificada, indica `{"acknowledge_unpublished_work": true}` después de revisar la
advertencia. Una suspensión fallida informa de su error y conserva los recursos
recuperables; nunca pasa en silencio a la destrucción.

Destruir elimina de forma permanente el entorno, el archivo de recuperación y el
registro de la sesión, incluidos los subagentes, después de indexar sus
conversaciones en el índice del historial.
Una vez completada la destrucción,
`GET /sessions/{id}` devuelve `404`. La conversación indexada sigue disponible a
través de las rutas de la API del historial y de `mj sessions --session <id>`;
restaurarla inicia una sesión nueva a partir del contexto de la conversación, no
del archivo de recuperación eliminado.

Interrumpir el turno mantiene el entorno y la sesión disponibles para más
prompts. Para una sesión que todavía se está iniciando, retira los prompts
retenidos para ella.
No existe ningún endpoint `/close` ni ningún parámetro `force`. La destrucción
solo está disponible a través de su endpoint autenticado dedicado, no de las
acciones genéricas del visor.

### Revisión antes del push

```text
POST /api/v1/sessions/{session_id}/review
GET  /api/v1/sessions/{session_id}/review
```

`POST` inicia una revisión del trabajo con commit de la sesión. Responde `202`
una vez abierta la revisión. Los cambios con seguimiento deben tener commit
antes. Una solicitud que no puede empezar responde `409` con el motivo en
`error`.

`GET` responde `200` con la revisión abierta, o `"review": null` cuando no hay
ninguna abierta. Aparece un veredicto cuando está disponible. Una sesión
desconocida responde `404`.

### Revisión terminada

```text
GET /api/v1/sessions/{session_id}/reviews
GET /api/v1/sessions/{session_id}/reviews?review=<review_id>
```

La salida por revisor de una revisión terminada, que se conserva después de que
se destruyan sus sesiones de revisor. Sin `review`, responde la revisión
terminada más reciente; con él, responde esa revisión. Un id de revisión
desconocido responde `404`, y una sesión desconocida responde `404`.

`review` es null cuando no hay ninguna revisión terminada registrada. En caso
contrario, lleva el id de la revisión, su hora de finalización y su resolución
(`completed`, `failed` o `cancelled`), y una fila por cada rol de revisión. Cada
fila indica el rol, su etiqueta, su id de comando, el id de la sesión hija del
revisor, el perfil, el modelo y el esfuerzo del revisor, el veredicto del rol y
el turno del revisor con su uso de tokens. `handback` lleva el texto a partir
del cual se decidió el resultado del rol, así que solo está presente cuando ese
revisor devolvió su informe y la revisión lo usó; un rol fallido, pendiente o
cancelado no tiene ninguno. Es posible que la sesión hija ya no exista; el turno
se lee de la contabilidad conservada.

### Reanudar una sesión suspendida

```text
POST /api/v1/sessions/{session_id}/resume
```

```json
{
  "profile_id": "codex",
  "target_id": "localhost",
  "workspace_id": "workspace-1",
  "queue": "start"
}
```

El cuerpo es opcional, igual que cada uno de sus campos: el propio registro de
la sesión proporciona el perfil, el destino y el espacio de trabajo con los que
se ejecutó por última vez, así que un POST sin cuerpo significa «continuar esta
sesión donde se quedó». `queue` es `start` o `discard`, y decide qué ocurre con
los prompts que estaban en cola cuando se suspendió la sesión; su valor
predeterminado es `start`.

```json
{
  "session_id": "session-1",
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost"
}
```

La respuesta es `202` con la configuración que usará realmente la reanudación.
Como la creación, responde antes de que la sesión esté en marcha: restaurar un
punto de control en un destino nuevo lleva minutos. Espera en la sesión sin
`turn_id` y la espera se bloquea mientras se ejecuta la reanudación, y luego
vuelve una vez que la sesión está activa; una reanudación que falla responde
`stopped` con el motivo.

Es la misma operación que ejecuta el asistente Reanudar del terminal, con la
misma comprobación previa del repositorio y el mismo traspaso entre harness. Una
sesión en ejecución se rechaza con `409`: suspéndela primero, o usa un
traslado para cambiar dónde se ejecuta una sesión activa. Una sesión sin
ningún punto de control que restaurar, como una cuyo inicio falló antes de
su primer punto de control, también se rechaza con `409`; elimínala con
`mj destroy`. El modelo y el esfuerzo no forman parte de esta solicitud:
aplícalos con `PATCH /sessions/{id}/config` una vez que vuelva la espera.

### Sacar el trabajo

```text
GET  /api/v1/sessions/{session_id}/diff
GET  /api/v1/sessions/{session_id}/files?path=src/main.rs
POST /api/v1/sessions/{session_id}/export
```

`diff` responde `text/x-diff` con un diffstat de los cambios con seguimiento
respecto a la base de inicio de la sesión y una lista aparte de los
archivos sin seguimiento. Agrega uno o varios parámetros de consulta `path` para
recibir un parche unificado de esas rutas con seguimiento, incluidos los cambios
con commit, preparados y sin preparar. Por ejemplo,
`GET /api/v1/sessions/{session_id}/diff?path=src/main.rs&path=README.md`.
Las rutas son literales y relativas a la raíz de la copia de trabajo. Las rutas
sin seguimiento se rechazan con `409`. Usa `mj fetch` para leerlas.

Agrega `base=<revision>` para elegir un commit de comparación explícito sin
cambiar la base de inicio registrada. Se aceptan revisiones de Git como
`HEAD~2`. Las revisiones desconocidas devuelven `409`. Agrega `json=true` para
recibir `application/json` con `diff`, `base`, `head` y
`head_descends_from_base`. Un resumen también incluye `tracked_files` con las
rutas y el número de líneas (o un marcador de binario), `untracked_files` con
hasta 500 rutas ordenadas y `untracked_total` con el recuento completo. Las
listas de archivos vacías pueden omitirse.

`base` y `head` son ID de commit resueltos. `head_descends_from_base` es
`false` después de un rebase, un amend o un reset que deja la base fuera del
historial de HEAD, así que la comparación puede incluir cambios del historial
además del trabajo de la sesión. Los workers antiguos pueden omitir campos o
requerir una actualización para estas opciones.

`files` lee un archivo o un directorio en el destino de la sesión. Un archivo
responde `application/octet-stream` con sus bytes; un directorio responde
`application/zip` con un archivo de todo lo que hay debajo, en el que los
enlaces simbólicos se guardan como enlaces en lugar de seguirse. Con
`list=true`, responde en cambio `application/json`: `{ "path", "entries": [...] }`,
donde cada entrada tiene `name`, `kind` (`file`, `directory`, `symlink` u
`other`), `size` en bytes, `modified` como RFC 3339 en UTC o `null`, y `target`
para un enlace simbólico. Un directorio lista sus entradas por orden de nombre;
un archivo se lista a sí mismo. En ambos casos, la cabecera `x-mj-fetched-path`
indica dónde se resolvió la ruta en el destino, codificada como formulario URL
porque una ruta no tiene por qué ser texto válido para una cabecera.

Una ruta relativa se resuelve en el directorio en el que se ejecuta el agente de
la sesión —el directorio del repositorio principal, sea cual sea el tipo de
destino—, así que una ruta que usaría el agente significa lo mismo aquí. Un `..`
llega a un repositorio hermano de un bundle de varios repositorios, como en
`../other/src/main.rs`, y se detiene en la raíz del espacio de trabajo que
comparten esos repositorios. Una sesión con un solo repositorio no tiene ningún
hermano al que llegar, así que ahí `..` se detiene en el propio directorio del
agente. Una ruta absoluta se lee tal como la escribe el destino, de modo que una
sesión puede leer las pruebas que cita otra sesión, como el informe de un
subagente o un sondeo en `/tmp`.

Después de resolver los enlaces simbólicos, la ruta debe estar dentro de ese
límite, en el directorio que contiene los directorios de informes de los
subagentes de la sesión o en el directorio temporal del destino. Una ruta vacía
es `400`. Una ruta fuera de esos directorios es `409`, igual que una ruta que no
existe y un worker instalado antes de que se pudieran obtener directorios;
reanudar la sesión actualiza el worker. Los archivos, los archivos de
directorios y los listados no tienen límite de tamaño de obtención. Las
respuestas de archivos y de archivos zip se transmiten con una longitud de
contenido; la detención del daemon termina un flujo activo. Los clientes pueden
reintentar esta lectura después de volver a conectarse al daemon de reemplazo.
La CLI y la herramienta fetch de MCP reintentan automáticamente las
transferencias interrumpidas después del reemplazo del daemon.

`export` acepta la forma que quieras:

```json
{ "kind": "patch" }
{ "kind": "branch", "branch": "review/one" }
{ "kind": "bundle" }
```

- `patch` responde un parche unificado de todos los cambios con seguimiento como
  `text/x-diff`. Usa `mj fetch` para leer los archivos sin seguimiento.
- `branch` hace push del HEAD actual de la sesión al remoto de push del
  repositorio (`remote.pushDefault`, o si no `origin`) y responde
  `{ "branch": "review/one", "remote": "origin" }`.
- `bundle` responde `application/octet-stream` con una cabecera
  `Content-Disposition: attachment; filename="<session>-<repo>.bundle"`.
  Los bytes son un bundle de git que acepta `git bundle verify`.

Condiciones previas, que responden todas `409` con el motivo:

| Exportación | Necesita |
| --- | --- |
| `diff`, `files`, `branch` | Un destino activo. Una sesión suspendida no tiene ninguno; usa el bundle. |
| `branch` | Una sesión inactiva —un push a mitad de turno publicaría un árbol que el agente todavía está cambiando—, un nombre de rama válido y un remoto de push configurado. |
| `diff` | Un commit base registrado, o una rama de sesión cuyo reflog todavía indique dónde empezó. |
| `bundle` | Commits posteriores a la base de la sesión. De una sesión activa se guarda primero un punto de control; una suspendida se lee de su último punto de control, así que esta exportación también funciona después de que el destino haya desaparecido. |

### Cambiar lo que muestra el tablero

```text
POST /api/v1/ui/requests
{"from_session_id": "3f2a…", "action": {"kind": "stage_settings",
  "edits": [{"path": ["notify", "bell"], "value": false}]}}
```

```json
{"id": 4, "dashboards": 1}
```

Cada tablero en el terminal conectado aplica la solicitud como si la persona
hubiera pulsado las teclas. `action.kind` es uno de los siguientes:

- `pane_size`, con `pane` (`sessions`, `targets` o `profiles`) y `size`
  (`minimized`, `standard` o `maximized`).
- `show_session`, con `session_id` y `placement` (`main`, `right` o
  `below`).
- `stage_settings`, con `edits`, una lista de rutas y valores de Configuración.

La configuración preparada abre Configuración con los cambios rellenados pero
sin guardar; solo el Guardar de la persona los escribe, así que esta ruta nunca
cambia la configuración. `from_session_id` es opcional e indica la sesión cuyo
agente lo pidió, para el aviso del tablero. El daemon comprueba la solicitud
completa antes de publicarla: una sesión, una opción o un valor desconocidos
devuelven **400** con el motivo, y no se muestra nada. Sin ningún tablero
conectado, devuelve **409**. `dashboards` cuenta los tableros que estaban
conectados para recibir la solicitud. El visor web no actúa sobre estas
solicitudes.

## Equivalencias en la CLI

| Comando | Ruta |
| --- | --- |
| `mj api-info` | — (imprime la URL base) |
| `mj workspaces list` | `GET /workspaces` |
| `mj workspaces create <name>` | `POST /workspaces` |
| `mj sessions` | `GET /sessions` |
| `mj sessions --session <id>` | `GET /sessions/{id}` |
| `mj new` | `POST /sessions` |
| `mj prompt --session <id> <text>` | `POST /sessions/{id}/prompt`, y luego `POST /sessions/{id}/wait` sobre el turno que devolvió |
| `mj message --session <id> <text>` | `POST /sessions/{id}/message` (desde tu propio shell, sin `sender_session_id`) |
| `mj wait --session <id>` | `POST /sessions/{id}/wait` |
| `mj transcript --session <id>` | `GET /sessions/{id}/transcript` |
| `mj diff --session <id> [<path>...]` | `GET /sessions/{id}/diff`, con un parámetro de consulta `path` por cada archivo seleccionado |
| `mj export --session <id> --kind patch\|branch\|bundle` | `POST /sessions/{id}/export` |
| `mj fetch --session <id> --path <path> [--ls]` | `GET /sessions/{id}/files?path=[&list=true]` |
| `mj suspend --session <id>` | `POST /sessions/{id}/suspend` |
| `mj resume --session <id>` | `POST /sessions/{id}/resume` |
| `mj destroy --session <id>` | `POST /sessions/{id}/destroy` |
| `mj interrupt-turn --session <id>` | `POST /sessions/{id}/interrupt-turn` |
| `mj review start --session <id>` | `POST /sessions/{id}/review` |
| `mj review status --session <id>` | `GET /sessions/{id}/review` |
| `mj review show --session <id> [--review <id>]` | `GET /sessions/{id}/reviews[?review=<id>]` |
| `mj stop-task --session <id> <task-id>` | `POST /sessions/{id}/background-tasks/stop` |
| `mj ui pane\|show\|settings …` | `POST /ui/requests` |

Estos comandos aceptan `--json`. `mj stop-task` imprime su informe agregado de
los ID de tareas aceptadas, omitidas y fallidas; los demás comandos imprimen la
respuesta de la ruta sin cambios.

## Una ejecución completa

```console
mj workspaces create scripts
mj new --workspace scripts --profile codex --target localhost --project-directory . \
  "add a README line"
mj wait --session <id>
mj prompt --session <id> "now add a test"
mj diff --session <id>
mj export --session <id> --kind bundle --out work.bundle
mj suspend --session <id> --acknowledge-unpublished-work
```

`mj transcript --session <id>` sigue respondiendo después de la suspensión: la
proyección y el registro de la sesión se conservan. Consulta el [ciclo de vida de las sesiones](/es/sessions/) para saber qué hacen la suspensión y
la reanudación, y los [límites de seguridad](/es/security/) para saber a qué da acceso el token.


## Descubrir y cambiar la configuración del modelo

`GET /api/v1/profiles/{profile_id}/config` devuelve `model`, `models`,
`efforts` y `observed_at` (segundos Unix). Cada opción contiene su `value`
exacto, su `name` para mostrar y una `description` opcional. Agrega
`?model=<value>` para descubrir las opciones de esfuerzo de ese modelo. La lista
contiene solo lo que deja pasar la lista de permitidos `models` del perfil (su
modelo actual siempre aparece); agrega
`?unrestricted=true` para obtener todo lo que anuncia el harness. Una caché vacía se rellena automáticamente con un
sondeo del harness sin prompt; no se crea ninguna sesión de proyecto ni ningún
contenedor. La primera consulta puede instalar el harness gestionado en el
controlador y tardar varios minutos. Por ahora, el descubrimiento requiere un
controlador Unix con los requisitos previos de instalación del harness y acceso
al proveedor del perfil.

La caché persiste entre reinicios del daemon, caduca a las 24 horas y se indexa
por la configuración del perfil y la versión de instalación del harness. Los
esfuerzos se guardan en caché por modelo. Las consultas en frío simultáneas
comparten el descubrimiento. Los fallos de sondeo se pueden reintentar y
devuelven `503` con su causa. Los workers gestionados activos con una
compilación coincidente refrescan sus entradas específicas del modelo. Los
harness en contenedor siguen siendo la referencia sobre la configuración que
aceptan realmente.

`POST /sessions` descubre y valida automáticamente el `model` y el `effort`
pedidos antes de crear el bundle o de aprovisionar. Un selector desconocido
devuelve `400` con los valores disponibles, después de refrescar las opciones
en caché. Con un `profile_id` omitido, el daemon usa el perfil predeterminado
guardado como ancla de admisibilidad y ordena los perfiles que ofrecen la
selección pedida por el margen de cuota ajustado a los momentos de reinicio de
las ventanas, con los perfiles con precio por uso (clave de API) después de
todos los perfiles de suscripción a los que les queda o puede quedarles cuota.
La configuración se aplica primero al modelo y luego al esfuerzo, usando las
opciones actualizadas del modelo. Un fallo de configuración posterior en el
destino deja la sesión disponible para repararla y lo notifica `wait`. No
consume un turno de prompt.

Las respuestas de sesión incluyen `config_options` con la `key`, la `label`, el
valor `current` y las `choices` de cada opción. Aplica una opción con:

```http
PATCH /api/v1/sessions/{session_id}/config
Content-Type: application/json

{"key":"model","value":"kimi-code/k3"}
```

La ruta espera a que se aplique la opción y devuelve la sesión actualizada. Las
opciones anunciadas no válidas devuelven `400`; un comando de configuración
rechazado devuelve `409` con su motivo. La inicialización debe terminar antes de
que quien llama cambie la configuración o envíe otro prompt. Después de reparar
una inicialización fallida, envía explícitamente un prompt nuevo; el primer
prompt original no se vuelve a reproducir.

```sh
mj models --profile kimi --json
mj models --profile kimi --model kimi-code/k3 --json
mj set-config --session "$id" --key model --value kimi-code/k3 --json
mj set-config --session "$id" --key effort --value high --json
```

## Selección del espacio de trabajo y detención del aprovisionamiento

`GET /api/v1/sessions?workspace_id=<id>` filtra la lista de sesiones. La CLI
resuelve `mj sessions --workspace <name>` a ese ID de espacio de trabajo. Sin un
selector, la lista incluye todos los espacios de trabajo.

`POST /api/v1/sessions` acepta `workspace_id`. Cuando la solicitud no indica
ninguno, usa el único espacio de trabajo de la instancia cuando hay exactamente
uno. Una instancia sin espacio de trabajo responde `409` e indica cómo crear
uno, y una instancia con varios necesita un `workspace_id` explícito. Ninguna
sesión se coloca en un espacio de trabajo que no listen el tablero y el visor.
El `mj new` de la CLI siempre indica su espacio de trabajo.
`GET /api/v1/workspaces` y `POST /api/v1/workspaces` son las rutas para elegir
de forma deliberada.

La suspensión (`POST /api/v1/sessions/{session_id}/suspend`) se acepta mientras
hay un aprovisionamiento u otra operación del ciclo de vida en curso. Cancela el
trabajo cancelable, impide el prompt inicial, espera a que la operación anterior
libere la propiedad y luego limpia. Las suspensiones repetidas se unen a la misma
operación. El `wait` de una sesión que se está suspendiendo devuelve `stopped`,
también cuando una inicialización anterior falló. Los errores de limpieza siguen
visibles en el estado de la sesión. Una suspensión cuyo reinicio del worker falla
deja la sesión en `error` con el fallo
registrado en su estado. Reintenta la suspensión después de resolver el error. Usa `mj destroy` solo cuando quieras descartar el entorno y la copia de recuperación.

La CLI y `mj api-info` sondean la compatibilidad con la API y obtienen las credenciales a través del control autenticado. Un
daemon anterior a esta API produce una instrucción explícita de ejecutar
`mj daemon restart`; no se realiza ningún reinicio automáticamente. Los visores
desactivados, los fallos de conexión, las versiones de API incompatibles y los
tokens que faltan tienen diagnósticos separados.


## Uso y transcripciones filtradas

`GET /api/v1/sessions/{id}/usage?after_seq=0&limit=200` devuelve los `turns`
registrados, `next_after_seq`, `latest_seq`, `totals` y `coverage`. Reanuda con
`next_after_seq`. Cada turno incluye la identidad del comando, la secuencia de
finalización, el resultado y un `usage` opcional. Las respuestas de espera
también incluyen el uso de ese turno cuando se notifica. Los registros persisten
después de la suspensión y del reinicio del daemon. El historial empieza con los
eventos proyectados por esta versión; el uso anterior no se rellena con
posterioridad.

El alcance del uso es `turn`, `last_request` o `unspecified`. El adaptador de
Claude gestionado notifica el turno completo. El adaptador de Codex gestionado
1.11.2 notifica el consumo de todas las solicitudes al modelo de un prompt,
incluida la cancelación. Las bases desconocidas al reanudar, los informes que
faltan o los reinicios de contadores conservan una cobertura incompleta
(`unspecified`). Los adaptadores de Codex anteriores y los informes históricos
conservan el alcance `last_request`. Los metadatos nativos del registro de
prompts de Grok y las notificaciones de finalización correspondientes notifican
el consumo del turno completo; los informes explícitamente incompletos conservan
el alcance `unspecified`. Los informes de Kimi conservan el alcance
`unspecified`. El adaptador de Muse gestionado 0.4.3 y
posteriores notifican el uso del turno completo en la respuesta al prompt y
omiten el informe cuando el backend no notificó ningún tramo del modelo; los
adaptadores de Muse anteriores no producen informes de tokens.
Solo los informes conocidos del turno completo contribuyen a `totals`. Cada
contador incluye `tokens` y `reported_turns`; `coverage` cuenta los turnos
registrados, los informes completos, los informes parciales de la última
solicitud, los informes no especificados y los informes que faltan. Un contador
ausente sigue ausente. Son totales notificados para los turnos cubiertos, no una
estimación de facturación.
El uso de Grok y de Muse también puede llevar `provider_details`: los campos
opcionales `model_calls`, `api_duration_ms`, el `elapsed_ms` del proveedor,
`cost` y un mapa `model_usage` indexado por los ID de modelo exactos del
proveedor (por ejemplo, `grok-4.6-build`). Muse notifica
`model_calls`, `api_duration_ms` y
`model_usage`, y ningún coste: el plan de Muse se mide por suscripción, así que
un turno no lleva precio. Cada fila de modelo usa los mismos campos de tokens
normalizados. La entrada completa ya incluye las lecturas y la creación de la
caché; la salida ya incluye el razonamiento. No vuelvas a sumar esos
subconjuntos a la entrada o la salida, ni sumes las filas de modelo al total del
turno de nivel superior.

El `cost` del turno lleva `usd_ticks` como entero exacto (10¹⁰ ticks por USD),
su decimal `usd` exacto como **cadena** e `is_partial`. Un coste parcial es un
subtotal notificado, no una factura completa. Un coste que falta significa
desconocido, no gratuito. El tiempo transcurrido del proveedor es distinto del
`elapsed_ms` de nivel superior de la espera de Mjolnir. Los informes duplicados
de respuesta y de notificación se concilian por la identidad nativa del prompt,
no se suman.
Estos detalles se recopilan para los turnos futuros; el uso histórico que falta
sigue faltando. Actualiza el controlador antes que los workers: los workers
nuevos requieren lectores del protocolo de relay 13 para conservar los detalles
del proveedor al verificar los hashes de los eventos. Los controladores nuevos
todavía pueden leer workers y registros antiguos.

`provider_session_cost`, cuando está presente, es el último importe acumulado de
la sesión notificado por el proveedor, con la moneda y la marca de tiempo de la
observación. No se suma entre reinicios de la sesión del proveedor. La ocupación
de la ventana de contexto no son tokens consumidos.

`GET /api/v1/sessions/{id}/transcript?role=agent&role=user&after_seq=0&limit=200`
filtra los roles seleccionados antes de aplicar el límite. Envía `role` una vez
para un rol o repítelo para seleccionar varios. Los roles son `user`, `agent`,
`thought`, `tool`, `terminal`, `plan`, `plan_proposal` y `system`. Omite `role`
para obtener todos los elementos; ese valor predeterminado de la API no cambia.
Usa `next_after_seq` para reanudar, también en las páginas filtradas vacías.
Cuando no quedan más elementos coincidentes, el cursor avanza sobre los roles
excluidos hasta `latest_seq`. El límite pedido es flexible cuando varios
elementos comparten una secuencia de eventos: todos los elementos empatados
viajan juntos para que la paginación no pueda saltárselos. Las actualizaciones
durante la transmisión se siguen devolviendo cuando avanza su secuencia.

Agrega `finished_only=true` para pedir solo los elementos del agente cuyo
`body.streaming` es `false`; esta opción no cambia la respuesta predeterminada.
Implica `role=agent`, así que omitir `role` o indicar solo `role=agent` funciona,
mientras que incluir cualquier otro rol devuelve `400 Bad Request`. En este
modo, `next_after_seq` es un cursor de reanudación exclusivo para el prefijo
terminado: nunca pasa de la secuencia del elemento del agente abierto más antiguo
en ese momento. Cuando se alcanza el límite de la página antes de esa barrera, el
cursor es la última secuencia devuelta; si no, avanza por las filas filtradas que
no son del agente hasta justo antes de la barrera, o hasta `latest_seq` cuando no
hay ningún elemento del agente abierto. Pasa exactamente ese cursor en la
siguiente consulta; el elemento abierto sigue siendo admisible y se devuelve
cuando se cierra su flujo. `latest_seq` sigue siendo la secuencia más reciente de
todos los roles y no es un cursor de reanudación para este modo.

Cerrado significa que `body.streaming` era `false` en la lectura de la
proyección. ACP todavía puede agregar después fragmentos tardíos al mismo
`stable_id`, lo que hace avanzar la secuencia de ese elemento. Un consumidor que
elimina duplicados solo por `stable_id` puede ignorar esa revisión tardía; la
consulta de solo terminados no promete la entrega de los fragmentos posteriores
al cierre.

```sh
mj usage --session SESSION --json
mj transcript --session SESSION --role agent --limit 20 --json
```


## Seguir los eventos y la actividad actual

`GET /api/v1/events` transmite eventos enviados por el servidor con la misma
autenticación y las mismas cabeceras de versión que las demás rutas v1. Los
filtros opcionales `session_id` y `workspace_id` se aplican conjuntamente. El
filtrado por espacio de trabajo usa el espacio de trabajo actual de la sesión.

Sin un cursor, el flujo sigue los nuevos eventos duraderos a partir de la
frontera actual de la base de datos. Usa `after_seq=0` para reproducir todo el
historial duradero conservado, o reanuda después de la última secuencia entregada
con `after_seq=N` o la cabecera `Last-Event-ID: N`. Los cursores contradictorios,
los valores negativos o fuera de rango y los cursores por delante de esta base de
datos devuelven 400. Los ID de secuencia son globales; los huecos en un flujo
filtrado son normales.

Cada trama SSE duradera tiene un `id` igual a su secuencia y un `event` que
coincide con el `type` del JSON. Por ejemplo:

```text
id: 42
event: input_resolved
data: {"seq":42,"session_id":"SESSION","recorded_at_ms":1789200000000,"type":"input_resolved","data":{"elicitation_id":"REQUEST","turn_id":12,"action":"accept"}}

```

| Evento | `data` |
| --- | --- |
| `turn_started` | `turn`: el ID de comando del prompt, `accepted_ordinal` (el ID de turno de la API, cuando se conoce), la posición inicial en la transcripción y la marca de tiempo de inicio. |
| `turn_ended` | `turn`: la identidad del comando y del turno, el ordinal y la marca de tiempo de finalización, el resultado y el uso notificado opcional. |
| `command_ended` | La identidad del comando, el propietario, el tipo, el resultado estructurado y la causa y la correlación opcionales. |
| `session_fault` | `reason` tipado, `message` y `command_id` que admite null, para un fallo a nivel de sesión. |
| `legacy_notice` | `original_type`, `message` y `command_id` que admite null, para diagnósticos históricos sin clasificar. |
| `input_required` | `turn_id` que admite null; `request` contiene la elicitación ACP normalizada y el esquema de respuesta para la entrada estructurada. Está ausente cuando Jev termina un turno con `awaiting_input`. |
| `input_resolved` | `elicitation_id`, `turn_id` que admite null y `action`; `cleared` significa que la solicitud desapareció sin que se observara una respuesta explícita. |
| `activity_changed` | Estado actual transitorio: `activity` contiene el `state` de la interfaz, `details` que admite null, `is_idle`, `waiting_for_input` y `capacity_retry`. Estas tramas no tienen `id` SSE. |

Los eventos terminales describen el objeto que terminó. Un `turn_ended` fallido
es la señal de que un prompt aceptado falló. Un `command_ended` fallido describe
su operación de control o de shell; no implica un turno del agente fallido.
`session_fault` registra un problema a nivel de sesión, no un cambio retroactivo
de los turnos completados. Estos eventos no prescriben reintentos ni pausas
automáticas.

`turn.outcome.kind` es `completed`, `input_required`, `cancelled`, `rejected`,
`interrupted` o `failed`. Los resultados sin éxito incluyen `reason` y
`message`; `stop_reason` conserva el valor original del harness. Los
diagnósticos del proveedor y el uso permanecen en `turn`. El agotamiento de la cuota es `failed` con el motivo `quota_limit`. Un rechazo
notificado por el harness, como un filtro de contenido del proveedor, es
`failed` con el motivo `provider_failure`.
Las terminaciones desconocidas del harness son `failed` con el motivo
`unrecognized_stop_reason`. Los eventos, `mj wait` y la representación de la
transcripción comparten esta clasificación; `wait` mantiene sus propios códigos
de salida.

`command_ended` incluye `owner` (`worker` o `daemon`), `command_id`,
`command_kind` y `outcome` (`succeeded`, `cancelled`, `rejected` o `failed`).
Los resultados sin éxito incluyen `reason` y `message`. Un comando de
cancelación con éxito tiene el resultado `succeeded`; su objetivo tiene el
resultado `cancelled`.
Los resultados de los puntos de control del daemon pueden incluir
`related_command_ids` para sus barreras en el worker. Un punto de control solo
tiene éxito después de que su archivo verificado y sus metadatos son duraderos.
La liberación de la barrera por sí sola no prueba que el punto de control haya
tenido éxito.

Por ejemplo, la desconexión del controlador libera la barrera de punto de
control de un worker:

```json
{"type":"command_ended","data":{"owner":"worker","command_id":"opaque-id","command_kind":"begin_checkpoint","outcome":"cancelled","reason":"controller_disconnected","message":"Checkpoint barrier cancelled because its controller disconnected"}}
```

Otros motivos son `owner_lost_on_restart`, `requested_cancellation`,
`admission_rejected`, `command_failed`, `worker_restarted`, `runtime_stopped`,
`runtime_failure`, `nonzero_exit`, `signaled`, `timed_out`, `startup_failed`,
`lifecycle_failed`, `runtime_unavailable`, `checkpoint_failed`,
`checkpoint_deferred`, `controller_restarted` y `provider_failure`.
Los motivos son hechos estructurados; la redacción de los diagnósticos y los
prefijos de los ID de comando no son contratos de clasificación.

Este contrato reemplaza los nuevos eventos genéricos `error`. La actualización
conserva los números de secuencia y las marcas de tiempo históricos, normaliza
los resultados de turno conservados y expone los antiguos errores genéricos como
`legacy_notice` con `original_type: "error"`. No adivina su dominio a partir de
los mensajes ni de los ID. Los workers antiguos sin causas terminales tipadas
también pueden producir avisos heredados hasta su actualización normal en estado
inactivo. Las causas de turno históricas que faltan son `legacy_unclassified`,
nunca se suponen inofensivas.
Las nuevas variantes de eventos guardados requieren una migración de la base de
datos hacia delante; los ejecutables antiguos incompatibles no pueden acceder a
ese almacén actualizado.

Los inicios y las finalizaciones de los prompts y las transiciones explícitas de
entrada se registran en el diario junto con su transacción de proyección del
relay, incluidas las transiciones intermedias dentro de un mismo lote de
proyección. La actividad se entrega a partir de la instantánea actual de la
interfaz después de ponerse al día con lo duradero, en cada conexión y cada vez
que cambia. La actividad intermedia breve puede fusionarse. Las tramas de
actividad no tienen `id` SSE; su `seq` en el JSON es la posición duradera que ha
alcanzado este flujo, no un ID único de evento de actividad. Varias
actualizaciones de actividad pueden compartir esa posición. No elimines
duplicados de la actividad por `seq`.
Solo se guarda la actividad más reciente de cada sesión, sin agregar un
historial de actividad. Las filas `activity_changed` históricas se omiten en la
reproducción y se eliminan en lotes acotados en segundo plano. La limpieza
conserva los eventos del ciclo de vida y las fronteras de secuencia; SQLite puede
reutilizar las páginas liberadas sin compactar el archivo de la base de datos.
El `details.kind` de la actividad es `turn`, `step`, `background`, `idle` o
`lifecycle`, con las marcas de tiempo de inicio o de inactividad disponibles y
una etiqueta. La actividad desconocida no tiene detalles. Inactivo usa la
clasificación existente de la interfaz: sin trabajo en primer ni en segundo
plano. El silencio transcurrido no produce un estado de bloqueo separado. La
entrada pendiente y los reintentos por capacidad siguen siendo hechos separados.

Mientras hay un turno o una llamada a herramienta en curso,
`details.last_activity_at_ms` indica cuándo llegó por última vez algo del
harness. Réstalo de la hora actual para obtener la duración del silencio.
Mjolnir publica este dato y no actúa en consecuencia: un turno que espera una
compilación larga está en silencio y sano, y terminar un turno por una suposición
destruye trabajo real. `mj wait` incluye la duración del silencio en su mensaje
de `timeout`, y `mj sessions --session` la imprime, para que un orquestador pueda
decidir si sigue esperando o llama a `mj interrupt-turn`. El campo está ausente
para una sesión inactiva, para una sesión que el daemon no puede ver en ese
momento y en los workers demasiado antiguos para notificar el reloj de ACP.

El historial duradero sobrevive a la detención de la sesión y al reinicio del
daemon, y se elimina cuando se olvida su sesión. El registro empieza con esta
versión; las transiciones antiguas no se rellenan con posterioridad. Los
consumidores deben guardar el último ID procesado y eliminar los ID duplicados
que se reproduzcan después de volver a conectarse. La actividad, en cambio, se
vuelve a sincronizar a partir de la instantánea actual al reconectarse y no
promete la reproducción de los estados intermedios. Los lectores lentos se
almacenan en búfer dentro de límites fijos y no pueden bloquear la ejecución de
la sesión. Los comentarios de mantenimiento de la conexión no llevan ningún
evento de la aplicación. Un fallo de
almacenamiento puede enviar una trama `stream_error` sin número y terminar el
flujo; vuelve a conectarte desde el último ID procesado. El visor web se suscribe a las actualizaciones de instantáneas en `/api/v1/viewer/events`.

```sh
mj events --session SESSION --after-seq 0
mj events --workspace-id WORKSPACE_ID --after-seq 42
mj --workspace WORKSPACE_NAME events
```

`mj events` imprime un evento JSON por línea. Omite el cursor para seguir solo
los eventos nuevos; pulsa Ctrl-C para detenerlo. Después de una conexión
interrumpida, reinícialo con la última `seq` impresa como `--after-seq`.

## Subir archivos y responder a preguntas estructuradas

`PUT /api/v1/sessions/{id}/files?path=input.json` acepta un cuerpo binario en
bruto de hasta 16 MiB y devuelve `{ "path": "input.json", "bytes": 123 }`.
La ruta es relativa al directorio del agente, igual que en las lecturas de
archivos, así que una subida queda donde la encuentra una lectura de la misma
ruta, y un `..` se detiene en el mismo límite. Se crean los directorios padre.
Las rutas absolutas, las rutas que sobrepasan el límite y las rutas con enlaces
simbólicos se rechazan. Los archivos existentes requieren
`overwrite=true`; la publicación es atómica.
El worker verifica el número de bytes esperado antes de la publicación, así que
las transferencias interrumpidas no pueden publicar archivos truncados.

La sesión debe tener un worker activo e inactivo, sin inicialización, trabajo en
cola ni trabajo en segundo plano activo. El controlador mantiene una barrera en
el worker durante la transferencia y luego la libera sin guardar un punto de
control. Las transferencias tienen un plazo de cinco minutos. Cancelar la
solicitud indica al subproceso que se detenga; la transferencia supervisada
conserva su propiedad hasta que el subproceso sale. Un archivo completo
publicado antes de la cancelación permanece en su sitio. Un worker instalado más antiguo
debe actualizarse reanudando la sesión antes de que este comando esté
disponible.

`GET /api/v1/sessions/{id}/elicitations` lista las solicitudes de entrada
estructurada pendientes. También aparecen como `pending_elicitations` en el
detalle de la sesión. Responde con
`POST /api/v1/sessions/{id}/elicitations/{request_id}` y uno de:

```json
{"action":"accept","content":{"name":"example"}}
```

```json
{"action":"decline"}
```

```json
{"action":"cancel"}
```

Las respuestas de texto libre usan un formulario ACP con un campo de cadena,
como el campo `name` de arriba. Las preguntas de elección y las aprobaciones de
planes usan el esquema que proporciona el harness; examina la solicitud
pendiente antes de construir la respuesta. Estas solicitudes explícitas emiten
`input_required`, y su resolución emite `input_resolved` en el flujo de eventos.
Una pregunta del asistente escrita solo en el texto del chat no es una
elicitación ACP. Cuando Jev identifica con confianza una pregunta así durante un
turno sin actividad, un evento `input_required` sin `request` precede a
`turn_ended`; responde con un prompt nuevo en lugar de con el endpoint de
respuesta a la elicitación.

La respuesta se comprueba con la solicitud real, incluidos los campos
obligatorios y las opciones permitidas, antes de enviarla. Un envío con éxito
devuelve 202; una solicitud desconocida devuelve 404 y una respuesta no válida
devuelve 400.

Agrega `"return_on_input": true` a una solicitud de espera para devolver
`input_required` con `pending_elicitations` cuando se necesite una respuesta
estructurada. Esto no significa que el turno haya terminado. Envía la respuesta
y luego vuelve a esperar. Las esperas normales conservan su comportamiento
existente ante las solicitudes estructuradas. Un turno completado con
`awaiting_input` devuelve `input_required` incluso sin `return_on_input`; sus
`pending_elicitations` pueden estar vacías.

```sh
mj put-file --session SESSION --path project/input.json ./input.json
mj put-file --session SESSION --path project/input.json --overwrite ./input.json
mj wait --session SESSION --return-on-input --json
mj elicitations --session SESSION --json
mj respond --session SESSION --elicitation REQUEST --response-file answer.json
```

`mj put-file` acepta `-` como origen para la entrada estándar binaria.
`mj respond` acepta una respuesta JSON posicional o `-` para la entrada
estándar. `mj prompt` también acepta `--return-on-input`. La CLI sale con éxito
ante los resultados `input_required` para que un orquestador pueda responder y
volver a esperar.

### Actualizaciones de contenedores

`GET /api/v1/sessions/{id}/container-upgrade` devuelve la imagen actual
inspeccionada, la imagen del destino seleccionada, las identidades inmutables
cuando están en caché, las rutas de montaje conservadas y la advertencia sobre
la capa escribible. Las disposiciones de conservación no compatibles devuelven un
error sin detener el worker.

`POST /api/v1/sessions/{id}/container-upgrade` acepta
`{"selection": <the preview>, "acknowledge_writable_layer_loss": true}`. El
daemon vuelve a comprobar la selección, guarda la solicitud y devuelve 202. Un
worker ocupado termina su trabajo aceptado antes del reemplazo; las solicitudes
en espera sobreviven al reemplazo del daemon. `DELETE` en la misma ruta cancela
una solicitud pendiente antes de que empiece el reemplazo. El estado del ciclo de
vida existente informa del progreso y de la cancelación.

`POST /api/v1/sessions/{id}/restart` realiza un reinicio normal del agente
dentro del contenedor existente, conservando su sistema de archivos. El
reemplazo del contenedor requiere la operación de actualización separada y su
confirmación.


## Rutas adicionales para agentes y clientes

Todas las rutas siguientes son relativas a `/api/v1`. Estas rutas aceptan la autenticación de la API descrita arriba, salvo `/prove`, que no requiere autenticación. El enrutador bearer también acepta una cookie del visor autenticada.

| Método y ruta | Solicitud y respuesta |
| --- | --- |
| `GET /usage/report` | Parámetros de consulta opcionales `profile`, `hour_start_ms`, `hour_starts_ms` separados por comas e `include_suspended`; devuelve el informe de uso de las sesiones. `hour_starts_ms` reemplaza a `hour_start_ms`. Consulta [uso y cuota](/es/usage-and-quota/). |
| `GET /sessions/{id}/usage/tree` | Devuelve el árbol de uso de la sesión, o 404 cuando no existe ninguna identidad contable. |
| `GET /sessions/{id}/notices` | Devuelve un array de los avisos de ejecución conservados, incluidos los avisos de limpieza después de la destrucción. |
| `POST /sessions/{id}/events` | El JSON `{"key":"producer-key","text":"event text","wake":false}` pone en cola un evento duradero; devuelve 202 con `key` e `inserted`. La clave hace que los reintentos sean idempotentes. Consulta [GitHub Watch](/es/github-watch/). |
| `GET /sessions/{id}/subagents` | Devuelve `{"subagents":[...]}`, sin los revisores. |
| `POST /sessions/{id}/turn-control` | Envía como JSON un comando de control del relay publicado por el worker y compatible; los comandos no compatibles devuelven 400. |
| `GET /sessions/{id}/suspend-preflight` | Consultas booleanas opcionales `dry_run`, `without_checkpoint`, `history_only`; devuelve la comprobación previa de la suspensión y los bloqueos. |
| `POST /sessions/{id}/suspend-resolve-blockers` | Resuelve los bloqueos que lo admiten y devuelve el informe de la resolución. |
| `GET /sessions/{id}/working-context` | Devuelve el contexto de trabajo de la sesión. |
| `GET /sessions/{id}/git-status` | Devuelve el estado de Git de la sesión. |
| `DELETE /sessions/{id}/container-upgrade` | Cancela una actualización de contenedor en curso. |
| `POST /checkpoints/purge-untracked` | El JSON selecciona exactamente uno de `session_id` o `all`; `dry_run` muestra una vista previa. Devuelve el informe de la purga. |
| `POST /projects/create` | El JSON `{"repository":"owner/name","public":false}` crea un repositorio de GitHub (privado de forma predeterminada) con el inicio de sesión de `gh` del equipo del daemon y lo guarda como proyecto; un simple `name` usa la cuenta de ese inicio de sesión. Con `target_id` y `directory`, indicados juntos para un destino bare, el repositorio se clona en esa carpeta en su lugar. Devuelve `repository`, `project` y `directory`; el que no corresponda de los dos últimos es null. Un 409 con el código `github_repository_exists` significa que el repositorio ya está en GitHub; repite la solicitud con `use_existing` en `true` para continuar con él. Consulta [espacios de trabajo y bundles](/es/workspaces-bundles/). |
| `PATCH /workspaces/{id}` | El JSON `{"name":"new name"}` renombra el espacio de trabajo; devuelve 204. |
| `POST /workspaces/{id}/touch` | Marca el espacio de trabajo como usado recientemente; devuelve 204. |
| `POST /workspaces/{id}/close` | Suspende las sesiones miembro y cierra el espacio de trabajo; devuelve 204 una vez terminado el cierre (o un error si falla la suspensión de los miembros). |
| `DELETE /workspaces/{id}/close` | Cancela un cierre en curso; devuelve 204. |
| `GET /workspaces/drafts` | Requiere autenticación del terminal. Devuelve los grupos de borradores de los espacios de trabajo. |
| `POST /workspaces/{id}/drafts/discard` | Requiere autenticación del terminal. El JSON `{"draft_id":null}` descarta todos los borradores desconectados del espacio de trabajo; indica un ID para descartar uno. Devuelve `{"count":N}`. |
| `GET /drafts/{id}` | Requiere autenticación del terminal. Devuelve `session_id`, `text` y `revision`, que admite null. |
| `PUT /sessions/{id}/terminal-draft` | Requiere autenticación del terminal. Campos JSON `client_id`, `owner_pid`, `revision` y `draft`; devuelve 204. |
| `POST /sessions/{id}/read-receipt` | Requiere autenticación del terminal. Campos JSON `client_id`, `workspace_id` y `through`; devuelve `{"ordinal":N}`. Consulta [notificaciones](/es/notifications/). |
| `GET /profiles/login-errors` | Devuelve los errores de inicio de sesión de los perfiles. |
| `GET /profiles/{id}/subagent-options` | Consulta `model` opcional; devuelve las opciones de modelo y de esfuerzo de subagente de un perfil. |
| `GET /wiki/search` | Busca en el historial con `q` y `limit` opcionales. Usa `archive_error=true` para incluir `status.error` si falló la importación del archivo. |
| `POST /wiki/sync` | Devuelve el estado de la importación del archivo de forma predeterminada. Usa `native=true` para iniciar un análisis de sesiones nativas o unirte al que está en curso y obtener su estado. Cada operación tiene su propio `epoch`. |
| `GET /wiki/sync/watch` | Parámetros de consulta obligatorios `epoch` y `after`; espera el estado de la sincronización y lo devuelve. |
| `GET /wiki/sessions/{id}` | Devuelve la información de la sesión indexada, o 404. |
| `GET /wiki/sessions/{id}/brief` | `max_chars` opcional; devuelve `{"markdown":"..."}`. |
| `GET /wiki/sessions/{id}/hits` | `q` obligatorio; `context_messages` y `per_message_chars` opcionales; devuelve los pasajes de la transcripción que coinciden. |
| `POST /wiki/sessions/{id}/restore` | El JSON requiere `profile_id` y `target_id`; opcionales `workspace_id`, `project_directory`, `model`, `effort`, `additional_mounts`, `resource_allocation` e `include_registration`. Devuelve `session_id` y, cuando se pide, `registered`. `additional_mounts`, `resource_allocation` e `include_registration` requieren autenticación directa por loopback. |
| `GET /prove?nonce=...` | Prueba de identidad sin autenticación: devuelve `{"mac":"..."}` calculado con el token de loopback. Un nonce no válido o ausente devuelve 400; un token de loopback vacío devuelve 404. |
