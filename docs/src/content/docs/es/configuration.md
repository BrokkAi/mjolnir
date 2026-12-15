---
title: "Referencia de configuración"
description: "Referencia completa de config.toml de Mjolnir, incluidos los perfiles, los secretos, los bundles, las máquinas, los entornos de ejecución, la revisión, el visor, las rutas y las sustituciones mediante variables de entorno."
sourceHash: "e2f81e496cfa"
---

Mjolnir guarda la configuración de cada usuario en `config.toml`. Los espacios
de trabajo, las sesiones, el historial de prompts, las elecciones de recursos
por sesión, los borradores y las marcas de lectura están, en cambio, en la base
de datos de estado de Mjolnir; no son campos de este archivo.

Abre **Configuración** con **prefix+s** para agregar o editar perfiles de
agente, máquinas SSH, proyectos, sustituciones de entornos de ejecución y
opciones de la interfaz. La paleta de comandos (**prefix+:**) también ofrece
**Administrar perfiles de agente**, **Agregar una máquina**, **Administrar
máquinas** y **Administrar entornos de ejecución**. **Agregar una máquina** pide
la dirección SSH de otro equipo (`user@host`, o un `Host` de la configuración
SSH), pone a la máquina el nombre del host, le pregunta qué puede ejecutar y
agrega los entornos de ejecución que encuentra allí; su página muestra el motivo
cuando no responde, y **Probar** vuelve a preguntar. No se requiere ningún
comando de configuración ni editar archivos. **Detectar perfiles** en la página
**Perfiles de agente** puede importar cuentas de agente existentes para
revisarlas.

Los destinos locales estándar se proporcionan automáticamente: localhost,
Podman, Docker y Apple container en macOS. Las entradas guardadas sustituyen sus
valores predeterminados. Los selectores de destino de nueva sesión, reanudación
y traslado comprueban cada destino en segundo plano, incluida la conectividad
SSH. Las comprobaciones
pendientes o fallidas bloquean Siguiente y muestran el motivo; pulsa
**prefix+shift+r** para volver a comprobar después de corregirlo.
Las comprobaciones no inician servicios detenidos, y el inicio hace una
comprobación previa final.

Configuración se niega a eliminar o reescribir configuración que usa una sesión
activa; agrega una entrada alternativa o detén primero la sesión. Los valores
predeterminados globales y la activación de perfiles siguen siendo editables.
**Detectar perfiles** y **Detectar entornos de ejecución** en Configuración
vuelven a ejecutar la detección. También puedes editar `config.toml`
directamente.

Si una sesión activa hace referencia a un perfil, un bundle o un destino que no
existe, Mjolnir se abre igualmente y marca esa sesión como necesitada de
reparación de la configuración. Selecciónala y pulsa Enter para ver los detalles
de la reparación, su transcripción conservada o Configuración.
El menú de la sesión en la web también ofrece indicaciones para repararla.
Restaura en Configuración la entrada indicada y vuelve a intentarlo. **Detectar
perfiles** puede volver a descubrir instalaciones, pero no puede reconstruir un
bundle o un destino personalizado arbitrario que se haya eliminado. Las demás
sesiones siguen accesibles, y los diagnósticos de configuración no cambian el
estado del ciclo de vida guardado de la sesión afectada.

Consulta [Perfiles y harness](/es/profiles/),
[Espacios de trabajo y bundles](/es/workspaces-bundles/) y
[Destinos](/es/targets/) para los conceptos en los que se basan estos campos.

## Ubicación y versión

Las rutas predeterminadas siguen los directorios de configuración y de datos del
sistema operativo:

| Archivo | Linux (directorios XDG predeterminados) | macOS |
| --- | --- | --- |
| Configuración | `~/.config/mjolnir/config.toml` | `~/Library/Application Support/mjolnir/config.toml` |
| Base de datos de estado | `~/.local/share/mjolnir/mj.sqlite3` | `~/Library/Application Support/mjolnir/mj.sqlite3` |

Define `MJ_CONFIG_DIR` para sustituir el directorio de configuración; Mjolnir le
añade `config.toml`. `MJ_DATA_DIR` sustituye el directorio de datos.

Pasa `--instance <name>` (abreviado `-i`, o `MJ_INSTANCE=<name>`) para ejecutar
una copia totalmente aislada: la configuración, la base de datos, el daemon y
los registros se mueven a `instances/<name>` dentro de los directorios
predeterminados. Para `--instance dev`:

| Archivo | Linux | macOS |
| --- | --- | --- |
| Configuración | `~/.config/mjolnir/instances/dev/config.toml` | `~/Library/Application Support/mjolnir/instances/dev/config.toml` |
| Base de datos de estado | `~/.local/share/mjolnir/instances/dev/mj.sqlite3` | `~/Library/Application Support/mjolnir/instances/dev/mj.sqlite3` |

En macOS, la configuración y los datos comparten el mismo directorio de
instancia en `Application Support`. Pon entre comillas las rutas que contienen
espacios cuando las uses en un shell.
Cada instancia ejecuta su propio daemon, así que las instancias en paralelo
nunca comparten sesiones. El nombre solo puede usar letras
ASCII, dígitos, `.`, `-` y `_`. Los `MJ_CONFIG_DIR`/`MJ_DATA_DIR` explícitos
siguen teniendo prioridad sobre los directorios de instancia.

Todo archivo actual empieza con la versión de esquema obligatoria:

```toml
version = 25
```

Las claves de nivel superior se enumeran a continuación. El antiguo interruptor
`[mailbox] enabled` también se acepta al leer y se guarda en
`[github.watch] enabled`.

| Clave | Tipo TOML | Obligatoria | Valor predeterminado | Finalidad |
| --- | --- | --- | --- | --- |
| `version` | entero | sí | ninguno | Versión del esquema de configuración; usa `25`. |
| `sidebar_size` | enumeración de cadenas | no | `"standard"` | Tamaño compartido de la barra lateral Sesiones: `minimized`, `standard` o `maximized`. |
| `language` | enumeración de cadenas | no | `"auto"` | Idioma de la interfaz (terminal, visor web y aplicación de escritorio): `auto`, `en`, `fr`, `es` o `pt-BR`. `auto` sigue la configuración regional del equipo o del navegador (`LC_ALL`, `LC_MESSAGES`, `LANG` o `LANGUAGE`, o el ajuste de idioma del propio sistema en Windows y macOS) cuando Mjolnir está traducido a ella, y muestra inglés en caso contrario. |
| `sessions_side` | enumeración de cadenas | no | `"left"` | Coloca la barra lateral Sesiones en el lado `left` o `right`. |
| `show_stopped_sessions` | booleano | no | se ignora | Retirado. Se acepta al leer archivos de configuración, pero no tiene efecto y se omite en el siguiente guardado. Las sesiones suspendidas aparecen en el cuadro de diálogo de reanudación. Una sesión detenida cuyo fallo te necesita también permanece en Sesiones hasta que se descarta, se reanuda o se destruye. |
| `spinner` | enumeración de cadenas | no | `"scan"` | Animación de actividad: `scan`, `pulse`, `wave`, `bars`, `shimmer` o `globe`. |
| `theme` | enumeración de cadenas | no | `"midnight"` | Paleta de colores del terminal: `auto`, `midnight`, `light`, `darcula`, `high-contrast`, `high-contrast-light`, `colorblind-dark`, `colorblind-light`, `catppuccin-mocha`, `catppuccin-latte`, `campbell`, `one-half-dark`, `one-half-light`, `solarized-dark`, `solarized-light`, `terminal-dark`, `terminal-light` o `mono` (sin colores). `auto` pregunta al terminal su color de fondo al arrancar y usa `midnight` sobre un fondo oscuro y `light` sobre uno claro, o `midnight` cuando el terminal no responde. Las paletas para daltonismo mantienen los fallos diferenciados del éxito y de las advertencias con daltonismo rojo-verde o azul-amarillo. Las paletas Campbell, One Half y Solarized coinciden con los esquemas de Windows Terminal del mismo nombre; `terminal-dark` y `terminal-light` usan el fondo propio del terminal y sus 16 colores ANSI, con un gris neutro para el texto secundario. Una variable de entorno `NO_COLOR` no vacía selecciona `mono` sea cual sea este ajuste. |
| `phone` | tabla | no | valores predeterminados de `[phone]` | Configuración del visor en el navegador. |
| `advanced` | tabla | no | valores predeterminados de `[advanced]` | Configuración opcional de visualización del terminal. |
| `notify` | tabla | no | valores predeterminados de `[notify]` | Cómo informa el tablero del terminal de las sesiones que te necesitan. |
| `guardian` | tabla | no | valores predeterminados de `[guardian]` | Configuración del guardián de aprobación de herramientas. |
| `images` | tabla | no | vacía | Repositorio de imágenes de proyecto publicadas y asignaciones de bundles. |
| `mcp` | tabla | no | vacía | Servidores MCP stdio que recibe cada sesión. |
| `review` | tabla | no | valores predeterminados de `[review]` | Configuración del revisor para la revisión de push. |
| `jev` | tabla | no | activado | Clasificación alojada de turnos y la recuperación de cuota que depende de ella. |
| `daemon` | tabla | no | se ejecuta en el host | Dónde se ejecuta el daemon: en este equipo, en un contenedor o en un host SSH. |
| `sessionwiki` | tabla | no | valores predeterminados de `[sessionwiki]` | Índice del Historial de sesiones y archivado automático. |
| `keys` | tabla | no | valores predeterminados de `[keys]` | La tecla de prefijo y los atajos de teclado de cada comando. |
| `profiles` | tabla de tablas con nombre | no | vacía | Cuentas y directorios personales de harness con nombre. |
| `bundles` | tabla de tablas con nombre | no | vacía | Conjuntos de repositorios con nombre para destinos gestionados. |
| `github` | tabla | no | sin App; vigilancia activada | Credenciales de la GitHub App y configuración de la vigilancia de eventos. |
| `machines` | tabla de tablas con nombre | no | vacía | Hosts con nombre en los que se ejecutan las sesiones. `local` está implícita aunque no aparezca. |
| `targets` | tabla de tablas con nombre | no | vacía | Entornos de ejecución con nombre, cada uno con la máquina en la que se ejecuta. |
| `subagents` | tabla | no | valores predeterminados de `[subagents]` | Elecciones de tareas globales y límites para los agentes hijos propios de Mjolnir. |
| `build_cache` | tabla | no | ninguno | Entrada de compatibilidad antigua. Una exclusión global se migra a las máquinas existentes y se omite al guardar. |

La pantalla Configuración del terminal agrupa la tecla de prefijo, `language`,
`sessions_side`, `spinner` y `theme` en **Interfaz**. Es una agrupación de
presentación: el prefijo sigue en `keys.prefix`, mientras que los otros
cuatro campos siguen en el nivel superior de `config.toml`.

Un archivo ausente o vacío se trata como la configuración predeterminada en la
versión 25. Las versiones anteriores adquieren los valores predeterminados en
memoria y se actualizan en el siguiente guardado normal. Los campos desconocidos
en los esquemas actuales de nivel superior, del visor, de la revisión, de
perfiles, de bundles y de repositorios son errores. Si un archivo declara una
versión más reciente de la que entiende esta compilación, Mjolnir recupera las
secciones que puede leer, pero trata el archivo como de solo lectura.
`mj doctor` informa de ese estado; actualiza Mjolnir antes de cambiarlo.

Los ID de perfiles, bundles, repositorios, máquinas y entornos de ejecución
siguen todos la misma regla: de 1 a 64 letras ASCII, dígitos, `.`, `-` o `_`.
No se permiten los ID `.` y `..`. Los ID son los nombres de las tablas TOML, por
ejemplo `work` en `[profiles.work]`.

Las sesiones se crean explícitamente con el asistente Nueva sesión o con la
CLI/API. Abrir un espacio de trabajo vacío no crea ninguna sesión. Los antiguos
ajustes `[startup]` se ignoran y se eliminan la próxima vez que se guarda la
configuración.

## Opciones de visualización avanzadas `[advanced]`

La tabla opcional `[advanced]` controla detalles útiles para diagnosticar la
actividad sin cambiar cómo se ejecutan las sesiones:

```toml
[advanced]
detailed_activity_clocks = false
session_order = "project"
# symbols = "ascii"
```

| Campo | Tipo TOML | Valor predeterminado | Comportamiento |
| --- | --- | --- | --- |
| `detailed_activity_clocks` | booleano | `false` | Cuando está activado, las filas normales de las sesiones y el encabezado de la conversación muestran relojes separados de turno, paso y segundo plano. |
| `session_order` | `"project"` o `"priority"` | `"project"` | `project` agrupa las sesiones bajo un encabezado por proyecto, en orden de creación. `priority` lista primero las sesiones que te necesitan (en espera, fallidas, no leídas, trabajando, inactivas), sin encabezados de proyecto. |
| `tool_output` | `"grouped"` o `"inline"` | `"grouped"` | Plegar juntas las llamadas completadas o mostrar las llamadas en línea. |
| `tool_output_lines` | entero | `5` | Filas de salida en línea, incluido el marcador de omisión; cero oculta la salida. |
| `auto_afk_minutes` | entero | `0` | Minutos sin actividad del operador antes de pasar a ausente; cero lo desactiva. |
| `symbols` | `"unicode"` o `"ascii"` | sin definir | Con qué glifos dibuja el tablero las marcas de estado, los bordes, las barras de los gráficos y los separadores. Sin definir, sigue al terminal: ASCII cuando `TERM` es `linux` o la configuración regional (`LC_ALL`, `LC_CTYPE`, `LANG`) no indica ninguna codificación UTF-8, y Unicode en caso contrario. |
| `implementation` | `"rust"` o `"go"` | sin definir | Resto de la v3.1.0, que ofrecía la compilación de Go junto a la de Rust; déjalo sin definir. Mjolnir se publica solo como compilación de Go, y el paso desde una instalación de Rust es de ida: la compilación de Go actualiza el almacén y la de Rust ya no puede abrirlo después. `"go"` no cambia nada, y `"rust"` se ignora con un aviso que lo indica. Configuración muestra el campo solo cuando el archivo ya lo define, para que se pueda borrar. |

La pantalla Configuración del terminal edita esta configuración en **Avanzado**. Los
relojes detallados no cambian cómo se ejecutan las sesiones: el estado normal
`Running` continúa durante el turno de origen y su trabajo en segundo plano.

## Teclas `[keys]`

La tabla opcional `[keys]` reasigna la tecla de prefijo y todos los comandos que
activa. Mjolnir sigue el modelo de tmux, descrito en [Interfaz del
terminal](/es/terminal-surface/#tecla-de-prefijo): pulsa el prefijo, suéltalo y luego
pulsa una segunda tecla. Un cambio aquí surte efecto la próxima vez que el
daemon recarga el archivo, en un segundo aproximadamente. La pantalla
Configuración del terminal muestra el prefijo en **Interfaz**; edita a mano los
atajos de los comandos.

```toml
[keys]
prefix = "ctrl+b"
new_session = "prefix+c"
refresh = ["prefix+shift+r", "f5"]
switch_workspace = "prefix+1..9"
pane_preset = ""
```

Cada campo acepta una cadena de tecla o una lista de ellas; una lista asigna
todas sus cadenas al mismo comando. Una cadena vacía (`""`) anula un atajo
predeterminado. La forma de rango `1..9`, opcionalmente con un modificador
delante, como `ctrl+1..9`, solo se acepta para `switch_workspace`; se expande
en nueve atajos, uno por dígito.

Una cadena de tecla está formada por tokens de modificadores unidos por `+` y,
después, un nombre de tecla. Los modificadores son `ctrl`/`control`,
`alt`/`option`/`meta`, `shift` y `cmd`/`command`/`super`.
Los nombres de tecla incluyen `space`, `enter`/`return`, `esc`/`escape`, `tab`,
`backspace`/`bs`, `delete`, `insert`, `home`, `end`, `pageup`, `pagedown`, las
teclas de flecha, `f1`–`f12`, nombres de signos de puntuación como `slash`,
`semicolon` y `backtick`, y cualquier carácter individual. Una letra mayúscula
se interpreta como la letra minúscula más `shift`. Un atajo que solo debe
activarse después de la tecla de prefijo lleva la marca `prefix+`, por ejemplo
`prefix+shift+n`; un atajo escrito sin esa marca se activa directamente, sin
prefijo.

Los atajos predeterminados:

| Campo | Valor predeterminado | Acción |
| --- | --- | --- |
| `prefix` | `ctrl+b` | La propia tecla de prefijo |
| `help` | `prefix+?` | Abrir la paleta de comandos (alias antiguo) |
| `settings` | `prefix+s` | Abrir Configuración |
| `detach` | `prefix+q` | Desconectar este terminal |
| `new_session` | `prefix+c` | Abrir el asistente de creación de sesiones |
| `resume` | `prefix+g` | Abrir el cuadro de diálogo de sesiones en todas las sesiones en ejecución, con las listas de reanudación, importación y archivo en sus otras pestañas |
| `workspace_manager` | `prefix+shift+n` | Abrir la gestión de espacios de trabajo |
| `focus_workspaces` | `prefix+w` | Enfocar la fila de pestañas de espacios de trabajo |
| `next_workspace` | `prefix+n` | Seleccionar el siguiente espacio de trabajo |
| `previous_workspace` | `prefix+p` | Seleccionar el espacio de trabajo anterior |
| `switch_workspace` | `prefix+1..9` | Seleccionar un espacio de trabajo por número |
| `next_pane` | `prefix+tab` | Enfocar el siguiente panel auxiliar |
| `previous_pane` | `prefix+shift+tab` | Enfocar el panel auxiliar anterior |
| `pane_size` | `prefix+shift+z` | Cambiar el tamaño del panel auxiliar enfocado |
| `pane_preset` | `prefix+b` | Alternar el preajuste de paneles del tablero |
| `refresh` | `prefix+shift+r` | Refrescar la capacidad de los destinos y la cuota de los perfiles |
| `palette` | `prefix+:` | Abrir la paleta de comandos |
| `cancel_operation` | `prefix+shift+c` | Cancelar un inicio, una reanudación o una detención en curso |
| `mark_all_read` | `prefix+a` | Marcar como leída la actividad no leída de las sesiones |
| `next_attention` | `prefix+o` | Ir a la siguiente sesión que te necesita |
| `previous_attention` | `prefix+shift+o` | Ir a la sesión anterior que te necesita |
| `web_viewer` | `prefix+u` | Mostrar la dirección y el código de acceso del visor web |
| `rename_session` | `prefix+shift+t` | Renombrar la sesión seleccionada |
| `toggle_transcript_rendering` | `prefix+t` | Alternar la transcripción renderizada/sin formato |
| `toggle_dictation` | `prefix+m` | Iniciar o detener el dictado |
| `changed_files` | `prefix+d` | Listar los archivos modificados de la sesión seleccionada |
| `open_subagents` | `prefix+shift+a` | Mostrar los subagentes de la sesión seleccionada |
| `session_actions` | `prefix+.` | Abrir el menú de acciones de la sesión seleccionada (también `.` en el panel Sesiones) |
| `interrupt_turn` | `prefix+i` | Interrumpir el turno en curso de la sesión seleccionada (Esc en el cuadro de redacción hace lo mismo) |
| `rename_workspace` | `prefix+shift+w` | Renombrar el espacio de trabajo actual en el cuadro de diálogo de espacios de trabajo |
| `close_workspace` | `prefix+shift+d` | Cerrar el espacio de trabajo actual desde el cuadro de diálogo de espacios de trabajo |
| `suspend_session` | `prefix+shift+x` | Suspender la sesión seleccionada (pregunta antes) |
| `restart_session` | sin asignar | Reiniciar la sesión seleccionada |
| `move_session` | sin asignar | Mover la sesión seleccionada a otro destino |
| `destroy_session` | sin asignar | Destruir la sesión seleccionada |
| `container_settings` | sin asignar | Editar la configuración del contenedor de la sesión seleccionada |
| `manage_profiles` | sin asignar | Abrir la gestión de perfiles |
| `manage_targets` | sin asignar | Abrir la gestión de destinos |
| `manage_machines` | sin asignar | Abrir la gestión de máquinas |
| `restart_daemon` | sin asignar | Reiniciar el daemon de Mjolnir |
| `notice_log` | sin asignar | Mostrar los últimos avisos de la barra inferior |
| `change_go_setup` | sin asignar | Cambiar la configuración de inicio rápido de `mj go` |
| `cycle_spinner` | sin asignar | Cambiar el estilo del indicador de actividad |

Las acciones que aparecen sin asignar no tienen tecla predeterminada porque son
destructivas o poco frecuentes, así que una tecla pulsada por error no debería
ejecutarlas; usa en su lugar la paleta de comandos (`prefix+:`) o asígnalas
aquí.

El área principal muestra una sola vista a la vez (consulta [Prioridad y la
vista de la sesión](/es/terminal-surface/#prioridad-y-la-vista-de-la-sesión)),
así que los comandos de los paneles de conversación de la antigua cuadrícula
dividida se han retirado. Sus campos (`split_vertical`, `split_horizontal`,
`close_pane`, `focus_pane_left`, `focus_pane_down`, `focus_pane_up`,
`focus_pane_right`, `zoom`, `last_pane`, `resize_mode`, los cuatro campos
`swap_pane_*` y los cuatro campos `resize_pane_*`) se siguen aceptando para que
los archivos existentes se carguen; sus teclas solo muestran un aviso de que el
comando se ha retirado.

Al cargar la configuración se rechaza una tabla `[keys]` no válida, igual
que cualquier otro error de configuración, con una excepción: un atajo que
escribes desplaza en silencio un atajo predeterminado en la misma tecla, porque
reasignar un comando a una tecla que otro comando tiene de forma predeterminada
es la forma normal de mover una tecla.

- El prefijo debe ser una combinación con modificador (con `ctrl`, `alt` o
  `super`) o una tecla de función; se rechazan una letra sola o una combinación
  solo con `shift`.
- Se rechaza un atajo directo (sin la marca `prefix+`) sobre un carácter
  imprimible sin modificar, porque el cuadro de redacción lee esa tecla como
  texto; escribe `"prefix+<key>"` en su lugar.
- Se rechaza un atajo directo sobre `ctrl+c` o `ctrl+v`: el tablero y el cuadro
  de redacción ya los tratan como cancelar y pegar.
- Se rechaza con `the prefix
  key cannot also be a direct binding` un atajo directo cuya tecla es igual al
  prefijo, porque esa tecla ya activa el prefijo y nunca llegaría al comando.
- Se rechaza un atajo de prefijo cuya tecla es igual al propio prefijo, porque
  esa combinación está reservada para enviar la tecla de prefijo literal
  (consulta [Interfaz del terminal](/es/terminal-surface/#tecla-de-prefijo)).
- Se rechazan dos atajos escritos por el usuario sobre la misma tecla, con un
  error que nombra ambos campos, por ejemplo
  `keys.pane_preset = "prefix+space": already bound
  by keys.help`.

Esta sintaxis de cadenas de teclas coincide con la propia tabla `[keys]` de
[herdr](https://github.com/herdrdev/herdr), así que una línea se puede copiar
sin cambios entre los dos archivos de configuración.

## Notificaciones `[notify]`

La tabla opcional `[notify]` controla cómo informa el tablero del terminal de
una sesión que no estás mirando cuando hace una pregunta, falla o termina con
una respuesta que no has leído. La sesión cuya conversación está en pantalla
nunca notifica.

```toml
[notify]
mode = "terminal"
bell = true
delay_seconds = 2
title = true
```

| Campo | Tipo TOML | Valor predeterminado | Comportamiento |
| --- | --- | --- | --- |
| `mode` | `"off"`, `"terminal"` o `"system"` | `"terminal"` | `terminal` emite el aviso sonoro del terminal, que te llega a través de SSH y de los multiplexores. `system` también publica una notificación de escritorio mediante `osascript` en macOS, `notify-send` en Linux o una notificación emergente de PowerShell en Windows. `off` no informa de nada. |
| `bell` | booleano | `true` | Si cada notificación emite el aviso sonoro del terminal. Desactívalo con `mode = "system"` para tener notificaciones de escritorio silenciosas. |
| `delay_seconds` | entero | `2` | Cuánto tiempo debe seguir necesitándote una sesión antes de que se informe, para que una pregunta que el agente responde por sí mismo pase inadvertida. |
| `title` | booleano | `true` | Mantener en el título de la ventana del terminal los recuentos, por ejemplo `mj · 2 waiting · 1 unread`, con independencia de `mode`. |

La pantalla Configuración del terminal edita esta configuración en
**Notificaciones**.

Consulta [notificaciones](/es/notifications/) para la bandeja de entrada y las
interfaces de entrega.

## Visor web `[phone]`

El nombre histórico de la sección sigue siendo `phone`, aunque controla el visor
web.

```toml
[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true
# tls_cert = "/absolute/path/fullchain.pem"
# tls_key = "/absolute/path/private-key.pem"
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | no | `true` | Inicia el visor con el daemon. |
| `bind` | cadena | no | `"127.0.0.1:3765"`; una instancia con nombre usa un puerto entre 38000 y 38999 | Debe interpretarse como una dirección de socket numérica, con puerto. |
| `tailscale_detect` | booleano | no | `true` | Permite descubrir y renovar automáticamente un certificado `ts.net` de confianza. |
| `tls_cert` | cadena de ruta | no | sin definir | Ruta de la cadena de certificados. Debe ir acompañada de `tls_key`. |
| `tls_key` | cadena de ruta | no | sin definir | Ruta de la clave privada. Debe ir acompañada de `tls_cert`. |

Una instancia con nombre (`MJ_INSTANCE=<name>` o `mj --instance <name>`) que no
define `bind` escucha en `127.0.0.1`, en un puerto entre 38000 y 38999 calculado
a partir de su nombre. El puerto se mantiene entre reinicios del daemon, así que
un enlace de inicio de sesión guardado en marcadores sigue funcionando, y no
choca con el puerto 3765 de la instancia predeterminada. Si el puerto está
ocupado de todos modos, por ejemplo por otra instancia con nombre cuyo nombre
corresponde al mismo puerto, el visor informa del conflicto e indica la línea
`bind` exacta que hay que agregar en `[phone]`. Los comandos `mj` que usan la
API HTTP, como `mj sessions`, `mj prompt` y `mj message`, necesitan el listener
del visor y fallan hasta que se resuelve el conflicto.

Un `bind` que no es de loopback se rechaza salvo que estén presentes las dos
rutas TLS explícitas. Cuando la detección de Tailscale tiene éxito, Mjolnir
puede anunciar un listener seguro fuera de loopback sin cambiar la alternativa
de loopback configurada. El TLS explícito tiene prioridad. Consulta
[Visor web](/es/web-viewer/) para el acceso y el inicio de sesión.

## Guardián `[guardian]`

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | no | `true` | Activa o desactiva globalmente el guardián de permisos de Mjolnir en todos los perfiles. `false` te envía inmediatamente las solicitudes pendientes en las revisiones del daemon y en las sesiones nuevas, por encima del `mjolnir_guardian = true` de cada perfil. |
| `local_classifier` | booleano | no | `true` | Ejecuta la primera etapa local de Wolf Defender Jev en ONNX, zero-shot y que solo aprueba, antes de escalar a la revisión auxiliar o por ACP. `false` omite la etapa 1 de inmediato sin cargar el modelo local. |
| `use_gpu` | booleano | no | `true` | Permite que el clasificador Wolf local use un proveedor de ejecución en GPU cuando lo haya (`false` mantiene en la CPU la inferencia de la etapa 1). Surte efecto la próxima vez que se inicie el servidor en segundo plano. |
| `gpu_device` | entero | no | dispositivo predeterminado | Índice antiguo del dispositivo GPU para el clasificador local. Bórralo para permitir la selección automática de WebGPU; DirectML usa el adaptador predeterminado. Surte efecto al reiniciar el daemon. |
| `container_permissions` | cadena | no | `yolo` | Política de aprobación para los contenedores recién creados: `yolo` o `guardian`. |

En Linux, `use_gpu` usa WebGPU sin instalar CUDA. Si el controlador gráfico rechaza todos los adaptadores de hardware pero ofrece Vulkan por software, WebGPU puede usar emulación por software, correcta pero a veces más lenta que la inferencia en CPU.

## Revisión automática `[review]`

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "high"

[[review.reviewers]]
model = "gpt-6.1-sol"
effort = "medium"
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `brief_writer` | tabla | no | sin definir | Redactor opcional del resumen de relación: `enabled` (booleano, `false` de forma predeterminada), `model` (cadena, obligatoria cuando está activado) y `effort` (cadena opcional). |
| `reviewers` | matriz de tablas | no | vacía | Hasta tres opciones, cada una con un `model` no vacío y un `effort` opcional. Cada opción la atiende un perfil activado que ofrece ese modelo y ese esfuerzo. |

Una lista de revisores vacía significa que no hay revisores configurados. Pulsa **Configurar automáticamente** en Configuración → Revisión de código para elegir revisores entre los modelos que anuncian los perfiles activados. Gana la primera combinación disponible: Terra con esfuerzo alto más Sol con esfuerzo medio; dos revisores Sonnet con esfuerzo alto; dos revisores DeepSeek Pro con esfuerzo alto; dos revisores Grok con esfuerzo alto; o dos revisores Kimi con esfuerzo alto. Los demás proveedores, incluidos Gemini, GLM y Muse, usan dos copias de su mejor modelo completo anunciado con esfuerzo alto. Cuando Terra y Sol están disponibles, no se agregan modelos de Anthropic. Dentro de una familia, se prefieren los modelos completos a las variantes reducidas como Flash o Mini; después, las ofertas por suscripción ganan a las de pago por uso; después, los modelos que ofrecen más perfiles activados; y después, la versión anunciada más reciente. Si no hay ninguna coincidencia, elige los revisores en **Configuración → Revisión de código**. Los revisores se ejecutan como sesiones hijas ocultas con conversaciones independientes. Consulta [Revisión de código](/es/turn-review/).

La revisión de push está disponible para las sesiones principales de Claude Code, Codex, DSH, Antigravity y Kimi. Reciben `request_review` y un bloqueo de push; los demás harness se ejecutan sin revisión y reciben un aviso en la transcripción.

Los antiguos ajustes `enabled`, `count`, `profile`, `model`, `effort` y `tier` se siguen pudiendo leer. Al guardar se escribe la nueva lista de revisores. Un antiguo modelo explícito se convierte en hasta tres opciones de revisor. Al arrancar el daemon, una antigua selección Auto se actualiza una vez tras descubrir las capacidades y se guarda como filas de revisores elegidos, o como una lista vacía cuando ningún modelo cumple los requisitos.

`mj new` y `mj import <harness>` aceptan `--review off|push` y `--reviewer MODEL[:EFFORT]`, que se puede repetir (hasta tres veces). Una elección de revisores a nivel de sesión sustituye `[review]` para esa sesión y activa la revisión salvo que la sesión use `--review off`. `/review` inicia una revisión de push del trabajo con commit.

En el terminal, estos campos de revisión se editan dentro de **Configuración**,
de modo que un solo Guardar o Cancelar se aplica a todo el borrador de
configuración. Configuración puede descubrir las opciones de modelo y esfuerzo
que admite el perfil de revisión seleccionado y filtra la lista de perfiles para
mostrar los perfiles de revisor compatibles.

## Dónde se ejecuta el daemon `[daemon]`

En el terminal o en la interfaz web es **Configuración → Preparación → Daemon**.
Guardar un cambio mueve el daemon de inmediato; las sesiones en ejecución
continúan.

```toml
[daemon]
runtime = "podman"
image = "ghcr.io/brokkai/mjolnir/daemon:latest"
mounts = ["/srv/projects"]
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `runtime` | cadena | no | `"host"` | `"host"` ejecuta `mj daemon-run` como un proceso en este equipo. `"podman"` o `"docker"` lo ejecuta en un contenedor de ese motor; `"ssh"` se conecta a un daemon remoto. Los entornos de ejecución de contenedores necesitan Linux; en otros sistemas el daemon se ejecuta en el host y lo indica. |
| `host` | cadena | no | sin definir | Dirección de OpenSSH para el entorno de ejecución `ssh`. |
| `instance` | cadena | no | instancia del cliente seleccionada | Instancia remota para SSH. |
| `ssh_args` | matriz de cadenas | no | `[]` | Argumentos adicionales de OpenSSH. |
| `remote_command` | cadena | no | `"mj"` | Ejecutable en el PATH del shell de inicio de sesión remoto. |
| `image` | cadena | no | la imagen del daemon de esta compilación | La imagen del contenedor del daemon. |
| `mounts` | matriz de rutas absolutas | no | `[]` | Otros directorios del host que el contenedor del daemon ve en la misma ruta. |

El daemon del contenedor es el propio `mj` de la imagen, compilado en la imagen
a partir del mismo commit que tu `mj`. Mjolnir usa una imagen solo cuando su
etiqueta `org.brokk.mjolnir.revision` es la revisión de tu compilación: la
`image` configurada o, si no hay ninguna configurada, la imagen del daemon de
esta compilación o cualquier imagen local que lleve esa etiqueta. Las imágenes
de las versiones publicadas siempre coinciden con su versión. Para una
compilación de desarrollo, `scripts/build-daemon-image.sh docker` (o `podman`)
compila una imagen correspondiente a partir de la copia de trabajo. Sin ella, el
daemon se ejecuta en este equipo e indica por qué.

El contenedor del daemon es un único contenedor de larga duración por instancia.
Usa los espacios de nombres de red y de procesos de este equipo y se ejecuta con
tu propio usuario, así que los clientes llegan al daemon en la misma dirección
de loopback y con el mismo ID de proceso que a un daemon en el host. Monta tu
directorio personal, los directorios de datos y de configuración de Mjolnir,
`/tmp` y tu directorio de ejecución en sus rutas del host, además de
`mounts`. Las sesiones locales también se ejecutan en el contenedor, con las
herramientas y el worker de la imagen, y siguen en ejecución cuando se reemplaza
el daemon. Las sesiones en contenedores llegan al motor del host a través de su
socket: el `/var/run/docker.sock` de Docker o tu socket de Podman, que Mjolnir
inicia con `systemctl --user start podman.socket` cuando no está en ejecución.
Un cambio de imagen o de montajes da lugar a un contenedor nuevo. El contenedor
anterior se elimina cuando ya no se ejecuta ninguna sesión en él.

## Servicio Jev alojado `[jev]`

```toml
[jev]
enabled = false
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | no | `true` | `false` detiene todas las solicitudes al servicio Jev alojado: la clasificación de turnos y la recuperación de cuota. |
| `fastino_key` | cadena o referencia a una variable de entorno o un secreto | no | sin definir | Clave de Fastino; acepta las mismas formas de valor que las entradas del entorno de un perfil. |

GLiDE (Fastino), a través del proxy alojado, clasifica las solicitudes actuales.
El veredicto de turno completado usa pruebas de la conversación y la actividad
recientes; los demás clasificadores reciben las pruebas propias de su tarea.
[Límites de seguridad](/es/security/#qué-sale-de-esta-máquina-de-forma-predeterminada)
enumera exactamente qué envía cada solicitud y adónde.

Con `enabled = false`:

- Los workers no clasifican los turnos. Un turno termina cuando el harness lo
  termina. Un turno que se queda en silencio mientras el agente espera una
  respuesta sigue en **Trabajando** hasta que el harness informa del final del
  turno, y después de una respuesta el estado de la sesión sigue los informes de
  tareas en segundo plano del propio harness.
- La recuperación de cuota no se ejecuta: una sesión detenida por un límite de
  cuota no se reanuda después del reinicio.

Los workers leen el interruptor al iniciarse, así que una sesión en ejecución
sigue el nuevo valor la próxima vez que se reanuda o se reinicia. En el terminal,
el interruptor es **Configuración → Privacidad → Jev (servicio alojado)**.

## Eventos de GitHub `[github.watch]`

`enabled` es un booleano que vale `true` de forma predeterminada y controla la
vigilancia de GitHub con independencia de `[jev]`. La vigilancia suscribe
automáticamente las sesiones a las pull requests y las issues que crean o
comentan, y sondea la actividad posterior.
Los subagentes worker atribuyen su actividad a la sesión a la que pertenecen. La
antigua clave `[mailbox] enabled` se sigue cargando en silencio; al guardar se
escribe `[github.watch] enabled`.

`interval_seconds` controla el intervalo de sondeo, y `api_base` selecciona el
endpoint de la API de GitHub.

`mj new --no-github-events` impide que la vigilancia de GitHub registre la
sesión como destinataria de entregas. Los subagentes heredan la opción. Ese es
el único efecto de la opción.

La vigilancia detecta las issues y las pull requests creadas, comentadas o
revisadas por las sesiones de nivel superior y orquestadoras (y por los
subagentes worker en nombre de su propietario), incluso en repositorios fuera de
la copia de trabajo de la sesión.
Los elementos vigilados siguen cursores independientes de la línea de tiempo y
de los comentarios de revisión de las pull requests, guardados por elemento en
SQLite, que eliminan los ID de evento repetidos y suprimen las acciones de la
propia sesión. Los avisos siempre incluyen el nombre del repositorio.

Consulta [GitHub watch](/es/github-watch/) para la entrega de eventos.

## Historial de sesiones `[sessionwiki]`

[SessionWiki](https://github.com/jbellis/sessionwiki) es una herramienta
independiente que indexa sesiones de programación con IA de muchas herramientas
en un único índice SQLite de texto completo. El daemon siempre escribe las
sesiones de Mjolnir en ese índice con el nombre de herramienta `mjolnir`, y el
Historial de sesiones busca en él. Esta sección solo elige si se archivan las
sesiones antiguas, porque el archivado es la única parte que elimina
algo.

```toml
[sessionwiki]
archive_after_days = 30
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `archive_after_days` | entero | no | sin definir (se conservan todas las sesiones) | Las sesiones suspendidas con más de este número de días se eliminan de Mjolnir una vez que el índice del historial las ha indexado. Se rechaza `0`. |

Una clave `enabled` escrita por una compilación anterior se sigue leyendo y
después se ignora; la indexación ya no es opcional.

Como la indexación está siempre activada y el Historial de sesiones solo busca
en el índice, la primera actualización a esta compilación construye el índice
antes de que se pueda buscar en Reanudar. El cuadro de búsqueda indica
**Indexando…** hasta que termina esa primera construcción, lo que, con un gran
corpus de sesiones de otras herramientas, puede tardar varios minutos. La lista
y las pestañas funcionan durante todo ese tiempo, y el cuadro se abre por sí
solo cuando termina la construcción.

El índice del historial usa la ubicación y el formato predeterminados de
SessionWiki. No hay ningún ajuste para la ruta del índice; define
`SESSIONWIKI_DATA` si lo mueves.
Un daemon que se ejecuta con un `MJ_DATA_DIR` sustituido indexa en su lugar en
`$MJ_DATA_DIR/sessionwiki`, de modo que un daemon de pruebas o de laboratorio
nunca escribe en tu propio índice. Cada instancia de Mjolnir indexa solo sus
propias sesiones, y todas las instancias comparten el mismo nombre de
herramienta, así que una sola búsqueda las abarca todas.

Consulta [Historial de sesiones](/es/sessions/#historial-de-sesiones)
para saber qué elimina y qué conserva el archivado, y para la regla de que la
herramienta de línea de comandos `sessionwiki` debe coincidir con la versión que
enlaza Mjolnir.

## Subagentes `[subagents]`

Una sesión de Claude, Codex, DSH u OpenCode puede usar la herramienta
`spawn_worker` de Mjolnir. Crear y Mover ofrecen
Nativos o Mjolnir. Nativos usa la delegación propia del harness. OpenCode recibe
las herramientas como `mj-agents_spawn` y similares, se entera de los hijos
terminados al final de su turno (no admite redirección durante el turno) y
pierde su propia herramienta `subagent` salvo que la elección sea Nativos. El
entorno de ejecución de DSH tiene subagentes propios: Mjolnir quita sus plugins
salvo que la elección sea Nativos, de modo que una sesión Mjolnir o Ninguno no
tiene un segundo árbol de delegación. Mjolnir necesita una opción sencilla,
configurada en Configuración → Subagentes o en config.toml, o una sustitución en
la sesión. La opción sutil es opcional, pero no se puede configurar sin la
sencilla. Cada categoría contiene uno o más pares `(model, effort)`
equivalentes entre sí (como máximo un modelo por proveedor, salvo para el oráculo):

```toml
[subagents]
max_concurrent = 8

[[subagents.primary]]
model = "your-claude-model"
effort = "high"

[[subagents.straightforward]]
model = "your-codex-model"
effort = "high"

[[subagents.subtle]]
model = "your-claude-model"
effort = "high"

[[subagents.oracle]]
model = "your-strongest-model"
effort = "high"
```

Cuando `[[subagents.primary]]` está configurado, `mj new` sin más (sin
`--profile` ni `--model`) reparte automáticamente la carga entre las opciones
principales configuradas.
`[[subagents.oracle]]` es opcional e independiente de las demás categorías: se
puede definir sin la sencilla. Indica el asesor de solo lectura que hay detrás
de la herramienta `ask_oracle`, que se ofrece automáticamente a todas las sesiones propietarias de un espacio de
trabajo, sea cual sea su elección de delegación. También se le pide una segunda opinión cuando la revisión
antes del push se detiene en una consulta. Las antiguas tablas singulares
`[subagents.<category>]` se siguen cargando como listas de un elemento, y las
claves retiradas `[subagents.yolo.*]` / `use_same_on_all_targets` se ignoran al
cargar y se omiten al guardar.

Cada opción requiere un modelo no vacío. El esfuerzo es opcional y, cuando se
especifica, ese modelo debe ofrecerlo; si se omite, se usa el valor
predeterminado del harness. El esfuerzo adaptativo ya no se admite. Cada opción configurada debe ofrecerla un perfil activado antes de que se pueda seleccionar Mjolnir. Los antiguos ajustes de
subagentes por perfil se ignoran y se eliminan al guardar, sin migrarse a las
opciones globales.

Con los dos tipos configurados, establece el `task_type` de la herramienta
`spawn_worker` en `straightforward` para trabajo acotado con un único camino
claro, como localizar y mapear código, ejecutar comandos exactos de compilación,
pruebas o barreras, y pequeñas ediciones mecánicas. Elige `subtle` para
implementaciones en varios archivos, incluidos los diseños ya decididos, las
ejecuciones operativas de varias etapas o la resolución de problemas, los
diagnósticos ambiguos, las decisiones de diseño y el trabajo con alto riesgo de
errores sutiles. Elige según el alcance y las ramificaciones. Con solo la
sencilla configurada, `spawn_worker` omite `task_type` y todos los hijos usan esa
opción. La sesión principal delega el trabajo acotado y se encarga ella misma del
trabajo más complejo. Mjolnir elige el perfil activado que ofrece el modelo y el
esfuerzo de ese tipo de tarea con más margen de cuota, ponderado según sus
momentos de reinicio.
El agente no puede cambiar la selección.
Los hijos no pueden delegar. `mj new --subagents native|mjolnir|none` usa
Mjolnir de forma predeterminada. Si la delegación de Mjolnir no está configurada
o no está disponible, Crear muestra un aviso y usa `native` donde se admite o
`none` en Antigravity.
Un `--subagents mjolnir` o `--orchestrators` explícito requiere que la
delegación de Mjolnir esté disponible. `mj move --subagents native|mjolnir|none`
conserva la política registrada cuando se omite, incluida cualquier sustitución
en la sesión.
`--subagent-straightforward M` y `--subagent-subtle M` sustituyen de forma
independiente su tipo de tarea correspondiente e implican Mjolnir. Un tipo no
especificado usa su opción global, así que se puede combinar una sustitución con
una opción global. Cada modelo y su esfuerzo opcional deben ofrecerlos un perfil
activado. Cada opción de esfuerzo requiere su opción de modelo correspondiente;
se rechazan `adaptive` y la combinación de una sustitución con `native` o
`none`. Si se omite el esfuerzo, se usa el valor predeterminado del harness. Las
opciones retiradas `--subagent-model` y `--subagent-effort` fallan con
indicaciones para usar las cuatro opciones por tipo. `none` (solo en la CLI)
deja a una sesión sin herramientas de delegación, sea cual sea su harness.

Cuando `[subagents].oracle` está configurado, todas las sesiones que poseen un espacio de trabajo reciben automáticamente el oráculo de solo lectura, independientemente de la política de delegación. `--subagent-oracle M` reemplaza el modelo del oráculo para esta sesión; `--subagent-oracle-effort E` es opcional, requiere el modelo y no admite `adaptive`.

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `primary` | tabla o matriz de tablas | no | vacía | Opciones de modelo y esfuerzo opcional para el inicio automático principal y los orquestadores. |
| `straightforward` | tabla o matriz de tablas | no | vacía | Opciones de modelo y esfuerzo opcional para el trabajo sencillo. |
| `subtle` | tabla o matriz de tablas | no | vacía | Opciones de modelo y esfuerzo opcional para el trabajo sutil. |
| `oracle` | tabla o matriz de tablas | no | vacía | Opciones de modelo y esfuerzo opcional para el oráculo de solo lectura. |
| `oracle_mode` | cadena | no | `"balance"` | `"balance"` elige un oráculo por sesión según la cuota restante; `"pool"` envía cada pregunta a todos los oráculos configurados y devuelve juntas sus respuestas identificadas. |
| `max_concurrent` | entero | no | `8` | Entre `1` y `64` plazas. Los workers activos que comparten un entorno cuentan contra su propietario. Cada orquestador activo con su propio entorno usa una plaza de su sesión principal, y sus workers cuentan contra su propio límite. Los workers activos que están inactivos ocupan una plaza. Los [subagentes en reposo](/es/sessions/#subagentes-en-reposo), los revisores y los oráculos no cuentan. |

Un archivo de configuración escrito antes de que existiera la elección por
sesión puede seguir teniendo aquí una clave `enabled`. Se lee y se ignora, y al
guardar se elimina.

Mjolnir ejecuta cada hijo con el modelo y el esfuerzo configurados en un perfil
activado que admite esa selección. Los perfiles con cuota de sobra tienen más
probabilidades de ser elegidos. Cada ventana de cuota (por ejemplo, la de 5
horas y la semanal) se compara con un gasto uniforme a lo largo de la ventana:
un 5 % restante tres minutos antes de un reinicio de 5 horas es mucho,
mientras que un 5 % restante seis días antes de un reinicio semanal no lo
es. Decide la ventana que va más por detrás de ese ritmo. Un límite para un
modelo concreto, como un límite semanal de Fable, solo cuenta para ese modelo.
Un perfil de pago por uso cuenta como exactamente al ritmo, así que una
suscripción con cuota de sobra va primero. Un perfil sin cuota restante y,
después, uno sin informe de cuota van los últimos.
En caso de empate, gana el propio perfil de la sesión principal. `mj doctor` muestra, para cada perfil, de dónde procede su cuota
y que los subagentes pueden usarla.

Un subagente termina su tarea devolviendo su informe a la sesión que lo inició.
Suspender esa sesión detiene sus subagentes y los elimina, sin una copia de
recuperación propia; solo se guarda la sesión principal.
Mjolnir avisa cuando un subagente aún no ha devuelto su informe, porque el
trabajo del que no ha informado se pierde. La conversación de cada subagente
detenido sigue pudiéndose buscar a través del Historial de sesiones
(`mj sessions --session <id>`). Cuando la sesión principal se reanuda, se indica a
su agente qué subagentes se detuvieron y si cada uno había devuelto su informe,
para que pueda volver a iniciarlos si todavía necesita su trabajo. Consulta
[Sesiones](/es/sessions/#los-subagentes-y-la-suspensión).

## Perfiles `[profiles.<id>]`

Cada perfil designa una instalación o cuenta de harness en el controlador:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
# enabled = false
# context_window_bytes = 131072
# guardian_review_model = "newest-flash"
# models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]

[profiles.codex-work.environment]
# PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
# PROVIDER_SETTING = "value"
# PROVIDER_API_KEY = { from_secret = "PROVIDER_API_KEY" }
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | no | `true` | Los perfiles desactivados siguen configurados, pero no se pueden seleccionar para trabajo nuevo, inicio de sesión, importación, revisión, informes de cuota ni inferencia con el modelo auxiliar. Las sesiones existentes en ejecución continúan. |
| `kind` | enumeración de cadenas | sí | ninguno | `codex`, `claude`, `kimi`, `grok`, `muse`, `open-code` (OpenCode), `dsh` o `antigravity`. `deepseek`, el harness DeepSeek retirado, no se carga. Un perfil cuyo tipo es `mimo`, el harness MiMo Code retirado, se ignora con una advertencia al cargar la configuración y se elimina del archivo en el siguiente guardado. |
| `home` | cadena de ruta | sí | ninguno | Directorio personal del harness en el lado del controlador, no vacío. Se recomienda encarecidamente una ruta absoluta. |
| `environment` | tabla de cadenas o referencias | no | vacía | Entorno que se pasa a los comandos del harness o del perfil. Cada valor es una cadena, `{ from_env = "NAME" }` o `{ from_secret = "NAME" }`; consulta [Secretos](#secretos-secretstoml). Las claves no pueden estar vacías ni contener `=`. Un perfil de Codex cuyo `config.toml` nombra un proveedor de modelos personalizado con `env_key` lee esa variable del entorno con el que se inició Mjolnir, salvo que se defina aquí; cuando no está definida en ninguno de los dos, el perfil no puede iniciarse, la configuración se carga igualmente y `mj doctor` indica cómo proporcionarla. Un perfil de DSH toma `DEEPSEEK_API_KEY` primero de la clave guardada en DSH (`.credentials.yaml` en su directorio personal), después del entorno con el que se inició Mjolnir, después del `.env` de su directorio personal y, solo entonces, de esta tabla. |
| `context_window_bytes` | entero | no | sin definir (alternativa de `262144` bytes) | Presupuesto conservador en bytes para la compactación de la transcripción entre harness; cuando se define, debe ser al menos `32768`. |
| `guardian_review_model` | cadena | no | sin definir (`newest-flash`) | Qué modelo revisa las acciones escaladas en el modo guardián de Codex: `newest-flash`, `session` o un identificador del catálogo de modelos del proveedor. Solo es válido en un perfil de Codex cuyo `config.toml` nombra un proveedor de modelos personalizado. Consulta [Perfiles](/es/profiles/#elegir-el-modelo-de-revisión-del-guardián). |
| `mjolnir_guardian` | booleano | no | `true` | Si el guardián de Mjolnir revisa las solicitudes de permiso de herramientas que llegan a Mjolnir con las aprobaciones configuradas (cuando `[guardian].enabled` también es `true`). Usa el clasificador local cuando está activado y, después, un modelo auxiliar directo configurado, con revisión por ACP en el harness y el modelo de la sesión cuando no hay ningún modelo auxiliar configurado. `false` envía las solicitudes pendientes al formulario de permiso de la persona. Disponible en todos los perfiles; se aplica a las sesiones nuevas. Consulta [Perfiles](/es/profiles/#desactivar-el-guardián-de-mjolnir). |
| `codex_profile` | cadena | no | sin definir | Superposición de perfil de Codex tomada del directorio personal del perfil. |
| `claude_permission_mode` | enumeración de cadenas | no | `"auto"` | Modo de permisos de Claude: `auto`, `accept-edits` o `manual` en los destinos que conservan las aprobaciones. |
| `load_balancing_may_consume_credits` | booleano | no | `false` | Permitir que un perfil de suscripción agotado use créditos de pago en el reparto de carga. |
| `third_party_models` | booleano | no | `true` | Disponibilidad de los modelos de terceros y del grupo de cuota de Antigravity. |
| `aws` | tabla | no | sin definir | Configuración del rol de Bedrock; consulta más abajo. |
| `models` | matriz de cadenas | no | vacía (se ofrece todo) | Valores exactos de modelo, tal como los lista `mj models --profile <id> --unrestricted`, que Mjolnir ofrece desde este perfil en los selectores de modelo de las sesiones, las opciones de subagentes, las plazas de revisión y Configurar automáticamente. El modelo actual del perfil siempre se ofrece. Los cambios se aplican sin volver a detectar. `mj doctor` avisa cuando un perfil anuncia más de 50 modelos sin esta lista, y de las entradas que el perfil no anuncia. Consulta [Perfiles](/es/profiles/#limitar-los-modelos-que-ofrece-un-perfil). |

La tabla opcional `[profiles.<id>.aws]` requiere `role_arn` (cadena). Acepta `session_policy` (cadena JSON), `session_policy_arns` (matriz de cadenas, vacía de forma predeterminada), `duration_seconds` (entero; sin definir, usa el valor predeterminado de AWS) y `source_identity` (booleano, `false` de forma predeterminada). Sin políticas, se aplica la política de sesión de Bedrock integrada.

La variable del directorio personal del harness del perfil no puede aparecer en
`environment`; define `home` en su lugar. Esas variables son `CODEX_HOME`,
`CLAUDE_CONFIG_DIR`, `KIMI_CODE_HOME`, `GROK_HOME`, el
`DSH_ACP_DATA_DIR` de DSH y `XDG_CONFIG_HOME` para Muse y OpenCode. Muse y
OpenCode también reservan `XDG_DATA_HOME`; sus directorios personales deben
terminar en `/muse` y `/opencode`,
respectivamente. Un perfil de DSH tampoco puede definir `DSH_ACP_DSH_HOME` (el
estado nativo de DSH está en el directorio personal del perfil),
`DSH_ACP_SYSTEM_PROMPT` (pon las instrucciones en `AGENTS.md`, en el directorio
personal del perfil) ni `DSH_ACP_PERMISSION_MODE` (lo decide el modo de permisos
del destino); un perfil que defina cualquiera de ellas no se carga.
Otros
ajustes de dsh-acp pueden ir en
`environment`: `DEEPSEEK_BASE_URL` (predeterminado: `https://api.deepseek.com`),
`DEEPSEEK_MODEL` (predeterminado: `deepseek-flash`) y `DSH_ACP_MODELS`
(predeterminado: `deepseek-flash,deepseek-v4-pro`).

Los perfiles no seleccionan ejecutables en el lado del destino. Todos los
workers bare, incluidos los de localhost, SSH y EC2, resuelven un entorno de
ejecución fijado exacto a partir de su caché gestionada. Mjolnir gestiona allí
`@brokkai/dsh-acp@0.8.4` y lo incorpora a las imágenes de sesión; se puede
reutilizar un `dsh-acp` compatible del destino que esté en el `PATH`. DSH
necesita Node.js 24.9 o posterior, y Mjolnir proporciona un Node.js 24.24.0
gestionado cuando hace falta.
Los contenedores usan el entorno de ejecución que proporciona su imagen o la
alternativa documentada del instalador. El comando `mj login` invoca el comando
canónico del harness en el lado del controlador desde el `PATH`.

Los perfiles no aceptan `model` ni `reasoning_effort`. Usa `/model` y `/effort`
o `/config` dentro de una sesión, o configura los valores predeterminados
propios del harness en su directorio personal. Por ejemplo, el modelo
predeterminado de un perfil de OpenCode y el enrutamiento de proveedores de
OpenRouter van en `opencode.json`, en su directorio personal, que las sesiones
reciben sin cambios salvo `permission`. Para
los archivos de credenciales, las listas de permitidos de la preparación, las
skills, las cuotas y las limitaciones de los harness, consulta
[Perfiles y harness](/es/profiles/).

## Servidores MCP `[mcp]`

`[mcp.servers.<name>]` agrega un servidor MCP stdio a cada sesión que inicia
Mjolnir, además de los propios servidores `mj-agents`, `mj-memory`, `mj-review`
y `mj-util` de Mjolnir. Cada harness usa el nombre como espacio de nombres de
las herramientas del servidor, así que solo puede contener letras ASCII,
dígitos, `-` y `_`, y no puede ser uno de esos cuatro nombres reservados.

```toml
[mcp.servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp.servers.linear]
command = "npx"
args = ["-y", "mcp-remote", "https://mcp.linear.app/mcp"]
env = { LINEAR_API_KEY = { from_secret = "LINEAR_API_KEY" } }
```

`command` es obligatorio y se resuelve en el destino de la sesión, no en la
máquina que edita la configuración. `args` es opcional. `env` acepta las mismas
formas literal, `{ from_env = "NAME" }` y `{ from_secret = "NAME" }` que el
entorno de un perfil (consulta [Secretos](#secretos-secretstoml)).

El mismo servidor se entrega por ACP a Codex, DSH, OpenCode, Grok, Muse y
Antigravity, y se escribe en el `.claude.json` preparado o en el `mcp.json` de
Kimi para esos dos harness. Los subagentes y los revisores hijos lo reciben
porque sus inicios usan la misma lista. Un servidor configurado no es
propio de Mjolnir: Mjolnir no le agrega ninguna regla de aprobación ni ningún
permiso de Antigravity, así que se aplican las preguntas normales del harness.

`mj mcp add`, `mj mcp list` y `mj mcp remove` editan esta sección. Las sesiones
nuevas reciben un servidor automáticamente; una sesión en ejecución necesita
`mj restart <session>` y una detenida necesita `mj resume <session>`. Un
servidor debe estar instalado en el destino de la sesión: una sesión en
contenedor o por SSH no ve un comando que solo existe en el host. Los
transportes HTTP y SSE todavía no se configuran aquí.

## Secretos `secrets.toml`

`config.toml` se copia en instancias aisladas, se pega en informes de errores y
lo leen los agentes que diagnostican una configuración. Una credencial escrita
en él como cadena simple viaja con él. Mantén las credenciales fuera de él
escribiendo una referencia en lugar de un valor en cualquier tabla
`environment`:

```toml
[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
GITHUB_TOKEN = { from_env = "GITHUB_TOKEN" }
```

| Forma | Valor que se pasa al harness |
| --- | --- |
| `"text"` | El texto tal como está escrito. |
| `{ from_secret = "NAME" }` | La entrada `NAME` del `secrets.toml` situado junto a este `config.toml`. |
| `{ from_env = "NAME" }` | La variable `NAME` del entorno del proceso que lee la configuración: el daemon para las sesiones, la CLI o la TUI para sus propios comandos. Inicia el daemon con la variable definida o usa `from_secret`. |

`secrets.toml` es una tabla plana de valores de cadena, en el mismo directorio
que `config.toml`, así que cada `--instance` tiene el suyo y copiar una
configuración nunca copia un secreto:

```toml
DEEPSEEK_API_KEY = "sk-..."
```

Haz que solo tú puedas leerlo (`chmod 600 secrets.toml`). Las referencias se
resuelven al leer la configuración. Una entrada que nombra una variable o un
secreto inexistente no impide que se cargue la configuración: el perfil o el
destino que la contiene no puede iniciarse hasta que exista el valor, sus
sesiones se rechazan indicando la entrada y el archivo, y `mj doctor` lo
notifica. Al guardar un ajuste se vuelve a escribir la referencia tal como
estaba, nunca el valor al que remitía.
`mj doctor` avisa de un `secrets.toml` que otros usuarios pueden leer y de
cualquier valor de entorno escrito como texto simple con un nombre que sugiere
una credencial, como `*_API_KEY` o `*_TOKEN`.

Una configuración que usa una referencia necesita un Mjolnir que la entienda;
una compilación anterior informa de que la entrada tiene un tipo no válido. Las
cadenas simples siguen funcionando en todas partes.

## Token de GitHub de las sesiones `[github]`

Usa `mj new --no-github-credentials` para negar la autenticación de GitHub a una
sesión y a todos sus hijos de Mjolnir, incluidos los oráculos y los revisores.
La carga de creación de la API y la herramienta `spawn_worker` de los hijos
aceptan `no_github_credentials: true`.
Un hijo también puede excluirse por su cuenta; no puede deshacer la exclusión de
su sesión principal. Esta elección se guarda con la sesión y se mantiene al reiniciar,
reanudar y mover. `--no-github-events` controla de forma independiente la
entrega de la vigilancia.

Para negar las credenciales de forma predeterminada a las sesiones nuevas de
esta instancia:

```toml
[github]
session_credentials = false
```

Cambiar este valor predeterminado no cambia las sesiones existentes. Los workers
excluidos no reciben ninguna variable de entorno ni ningún archivo con el token
de GitHub, rechazan las renovaciones del token y usan configuraciones de `gh`
y de Git independientes y sin autenticar. El nombre y el correo electrónico del
autor de Git siguen disponibles. Los repositorios públicos y los datos de la API
se siguen pudiendo leer de forma anónima. Un destino bare comparte los archivos
legibles de la cuenta Unix; este ajuste no aísla el sistema de archivos ni
impide el uso deliberado de otras credenciales de esa cuenta. Un hijo también
comparte el sistema de archivos de su sesión principal.
El daemon puede seguir autenticando su propio aprovisionamiento de repositorios
sin pasar la credencial al worker.


Define un archivo de token en el lado del controlador para dar a las sesiones un
PAT de GitHub dedicado en lugar del inicio de sesión de la CLI de GitHub del
host:

```toml
[github]
session_token_path = "~/.secrets/gh_agents_pat"
```

La ruta debe ser absoluta o empezar por `~/`; se lee en el host del daemon.
El archivo contiene solo el token, opcionalmente seguido de un salto de línea.
El token nunca se escribe en la configuración ni en los puntos de control. Un
archivo configurado que no se puede leer o validar informa de un error en lugar
de recurrir a una credencial más amplia.

Esta sustitución tiene prioridad sobre los tokens de sesión de la GitHub App y
sobre la búsqueda de `GH_TOKEN`, `GITHUB_TOKEN` o `gh auth token` del host. Se
aplica a las sesiones bare locales, SSH, EC2, de contenedor local, de contenedor
remoto y de subagentes. Cada inicio, reinicio y reanudación lee el contenido más
reciente del archivo. La sincronización normal de credenciales también puede
actualizar las sesiones en ejecución, normalmente en 60 segundos. Los
contenedores siguen recibiendo la credencial seleccionada como `GH_TOKEN` al
crearse.
Quitar el ajuste restaura la selección anterior de credenciales de la App o del
host. El inicio de sesión de la CLI de GitHub del host y los tokens de la App
explícitos de `mj github-token` no cambian.

## GitHub App `[github.app]`

Una GitHub App opcional puede proporcionar tokens de instalación para
repositorios privados de bundles sin poner un token de usuario de larga duración
en el entorno del daemon. El daemon lee la clave privada PEM de la App en el
host controlador. La clave y los tokens de instalación no se guardan en la base
de datos ni en los puntos de control de las sesiones.
Sin esta sección, Mjolnir sigue usando `GH_TOKEN`, `GITHUB_TOKEN` o
`gh auth token` como antes.

```toml
[github.app]
app_id = 1234
private_key_path = "/home/me/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

`app_id` es el ID de la GitHub App, y `private_key_path` indica su clave privada
RSA PEM en el host controlador. La tabla opcional `installations` asocia los
nombres de usuario de los propietarios de GitHub (organizaciones o usuarios) con
los ID de instalación. Los propietarios que no aparecen ahí se descubren a
través de la API de GitHub y el daemon los guarda en caché. Encuentra el ID de
instalación en la página de configuración de la App instalada.

`session_permissions` y `token_permissions` son tablas opcionales que asocian nombres de permisos de GitHub con `"read"` o `"write"`. Solicitan la concesión completa para los tokens de sesión y para `mj github-token`, respectivamente; cuando no están, se usa la concesión completa de la instalación.

Cada sesión gestionada solo puede usar repositorios de una única instalación de
la App. Un bundle que se resuelve en varias instalaciones se rechaza al crear la
sesión. Los tokens de la App se renuevan antes de que se acerque su caducidad
y se entregan a las sesiones remotas o en contenedor en ejecución durante la
sincronización de credenciales. Las sesiones bare locales también reciben
renovaciones periódicas cuando las credenciales de sesión están configuradas.

Consulta [Credenciales de la GitHub App](/es/github-app/) para crear una App y
configurar sus permisos sobre los repositorios.

## Imágenes publicadas `[images]`

`repository` es una cadena opcional con el espacio de nombres del registro. `bundles` es una tabla que asocia los ID de bundle con tablas de cadenas que asocian cada plataforma con una referencia de imagen; `mj image build` escribe estas asignaciones.

Las claves retiradas `runtime` y `prefer` de `[quota]` se aceptan y se ignoran, y después se eliminan al guardar. Consulta [uso y cuota](/es/usage-and-quota/).

## Bundles `[bundles.<id>]`

Un bundle es un conjunto no vacío de repositorios. El repositorio principal se
convierte en el directorio de trabajo del agente; los demás repositorios son
raíces adicionales del espacio de trabajo.

```toml
[bundles.bifrost-dev]
primary_repo = "app"
cpus = "16"
memory = "16g"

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

Campos del bundle:

| Campo | Tipo TOML | Obligatorio | Validación y comportamiento |
| --- | --- | --- | --- |
| `primary_repo` | cadena | sí | Debe coincidir exactamente con un `id` de repositorio de este bundle. |
| `repositories` | matriz de tablas | sí | Debe contener al menos un repositorio. |
| `cpus` | cadena | no | Sin definir. El número predeterminado de CPU del contenedor para las sesiones de este bundle, por ejemplo `"16"`. Define tanto `cpus` como `memory`, o ninguno. |
| `memory` | cadena | no | Sin definir. La memoria predeterminada del contenedor para las sesiones de este bundle, por ejemplo `"16g"`. Define tanto `cpus` como `memory`, o ninguno. |

Campos del repositorio:

| Campo | Tipo TOML | Obligatorio | Validación y comportamiento |
| --- | --- | --- | --- |
| `id` | cadena | sí | ID válido y único dentro del bundle. |
| `github` | cadena | exactamente un origen | URL de Git de red o forma abreviada de GitHub; no se puede combinar con `local`. |
| `local` | cadena de ruta | exactamente un origen | Ruta Git absoluta en el lado del controlador que se usa para resolver sus remotos de red; no se puede combinar con `github`. |
| `destination` | cadena de ruta | sí | Ruta relativa no vacía bajo el espacio de trabajo del destino; sin componentes `.` ni `..`. |

La clave `github` acepta URL HTTP(S), SSH, SSH de estilo scp y `git://` en
cualquier host, además de la forma abreviada `owner/repository` de GitHub. Los
orígenes no pueden contener espacios en blanco ni empezar por `-`. Mjolnir quita
la información de usuario HTTP antes de guardar, conserva los nombres de usuario
SSH y usa la URL guardada para fetch y push. Los repositorios privados
fuera de GitHub todavía no tienen una vía para las credenciales en los contenedores. Una ruta `local` se inspecciona para obtener esa configuración; sus
commits locales, cambios preparados, cambios sin preparar y archivos sin
seguimiento quedan excluidos de un clon aislado. Las rutas `destination` de los
repositorios no pueden ser iguales ni ser antecesoras o descendientes unas de
otras.

Los bundles los usan las sesiones en contenedor y en EC2. Las sesiones bare
nuevas seleccionan, en cambio, un directorio existente: un directorio bare local
puede ser una carpeta simple, mientras que un directorio bare por SSH debe ser
un proyecto Git con commits. `git_ref` ya no se acepta; quítalo y usa la rama
predeterminada del remoto de origen. Consulta
[Espacios de trabajo y bundles](/es/workspaces-bundles/) para los remotos de
red, los clones aislados y la memoria de proyecto.

## Máquinas `[machines.<id>]`

Una máquina es un host en el que se ejecutan las sesiones: este equipo o un host
SSH, incluido un host EC2 creado con `mj ec2 create`. Es dueña de los datos de conexión,
del directorio remoto de espacios de trabajo que usan los entornos de ejecución
bare y de la caché de compilación mbx que comparten todos sus entornos de
ejecución.

La máquina `local` es este equipo. Siempre existe, así que un archivo solo la
nombra cuando tiene un ajuste propio.

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Valores aceptados |
| --- | --- | --- | --- | --- |
| `kind` | enumeración de cadenas | sí | ninguno | `local` o `ssh`. Solo el id `local` puede tener `kind = "local"`. |

### `local`

```toml
[machines.local]
kind = "local"

[machines.local.build_cache]
max_size = "50GiB"
```

El único ajuste es la caché de compilación compartida que se describe más abajo.
Omite la tabla por completo para usar los valores predeterminados propios de
esta máquina.

### `ssh`

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
identity_file = "/home/me/.ssh/mjolnir"
extra_args = ["-o", "ServerAliveInterval=30"]
workspace_prefix = ".local/share/hel/workspaces"
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `host` | cadena | sí | ninguno | Host de OpenSSH o alias de configuración; no vacío y sin espacios en blanco. |
| `user` | cadena | no | sin definir (valor predeterminado de SSH o de la configuración) | No puede estar vacío, contener espacios en blanco ni contener `@`. |
| `identity_file` | cadena de ruta | no | sin definir (valor predeterminado de SSH o de la configuración) | Ruta de la clave privada que se pasa a SSH; no es obligatorio que sea absoluta. |
| `extra_args` | matriz de cadenas | no | vacía | Argumentos adicionales de OpenSSH, que se pasan en orden. |
| `os` | cadena | no | `"posix"` | `"windows"` marca un host Windows cuyo shell predeterminado de OpenSSH es `cmd.exe`. Solo puede ejecutarse en él un entorno de ejecución bare, directamente en una copia de trabajo seleccionada (sin clon gestionado, bloqueo de revisión, sandbox de git ni herramientas MCP de Mjolnir); se rechaza cualquier otro tipo de entorno de ejecución en esa máquina. Los puntos de control, la suspensión, la reanudación y el traslado aún no se admiten allí. |
| `workspace_prefix` | cadena de ruta | no | `".local/share/hel/workspaces"` | Prefijo de ruta por sesión para el ciclo de vida y la limpieza de los entornos de ejecución bare de esta máquina. No selecciona ni reubica el proyecto Git remoto. Puede ser relativo al directorio personal o absoluto de forma segura. |

`host` y `user` se combinan como `user@host`; pon solo el host o el alias en
`host`. `workspace_prefix` no puede estar vacío, ser `/`, `.` o `~`/`~/` sin
más, ni contener `..`. Un `~/` inicial en una ruta más larga se interpreta como
relativo al directorio personal del inicio de sesión remoto.

Dos máquinas no pueden describir la misma conexión SSH; una máquina es un
host.

### Hosts EC2 persistentes

`mj ec2 create <instance-type> --zone <zone> --cpus <count> --memory-gib <GiB>` aprovisiona una máquina SSH con un
destino Podman. `mj ec2 list --region <region>` lista los hosts y
`mj ec2 destroy <name> --region <region>` elimina uno. Las instancias sobreviven a las sesiones.
El antiguo tipo de máquina `aws-ec2` solo se lee para registros históricos y no
puede lanzar sesiones. Consulta [AWS EC2](/es/aws/) para las opciones de los
comandos y del almacenamiento.

Las sesiones en ejecución publican puntos de control incrementales en vivo en el almacén local `session-mirrors/` del daemon al conectar el worker, terminar un turno, cambiar una referencia o commit de Git, recibir un aviso de interrupción de EC2 Spot y suspender explícitamente. El trabajo posterior al último espejo publicado todavía puede perderse si desaparece el destino.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contiene archivos temporales grandes, evidencias y recibos. Está excluido de Git y de los espejos de puntos de control del daemon. Mover a otra máquina lo transfiere directamente; Suspender lo descarta después de la confirmación para descartar keep.

En destinos EC2 Spot, `.mj/keep` se sincroniza con S3 de forma predeterminada; en otros destinos EC2, actívala con `keep_s3 = true` (la opción de configuración del destino EC2; Automático la activa en Spot) o `mj ec2 create --keep-s3`. El bucket predeterminado, `mj-keep-<account-id>-<region>`, se crea cuando se necesita, con acceso público bloqueado, cifrado predeterminado AES-256, versionado desactivado y una regla que cancela las cargas multiparte incompletas tras un día. Cámbialo con `keep_bucket = "s3://bucket[/prefix]"` o `--keep-bucket s3://bucket[/prefix]`; usa `keep_bucket = "off"` o `--keep-bucket off` para desactivar la sincronización, incluso en Spot.

El daemon firma previamente URL de corta duración con sus credenciales de AWS y las envía por el relay SSH; no se requiere un rol de IAM para la instancia. El worker carga los archivos modificados directamente a S3 al conectar el worker, terminar un turno, cambiar una referencia o commit de Git y recibir un aviso de interrupción Spot, con cargas multiparte por encima de 16 MiB; el daemon completa esas cargas y elimina las claves borradas. Tras la pérdida del host EC2, el reemplazo automático o `mj resume` en cualquier destino descarga los archivos guardados y verifica su SHA-256 antes de iniciar el worker. Si falla la descarga o la verificación, Reanudar se interrumpe antes de iniciar el worker, impidiendo que un directorio vacío sobrescriba S3. La barrera por pérdida de Spot conserva el prefijo; Suspender o Destruir intencionalmente, o Mover a un destino sin la misma configuración de keep en S3, elimina el prefijo de la sesión y las cargas multiparte incompletas.

### Caché de compilación `[machines.<id>.build_cache]`

Las sesiones Linux sin aislamiento locales o por SSH y las sesiones de
Podman/Docker comparten de forma predeterminada las cachés de compilación
nativas de Go, Gradle, Turbo, Nx y Bazel. Mjolnir detecta las herramientas a
partir de los manifiestos de la raíz de la copia de trabajo; no adopta ni
instala ningún sistema de compilación. Las cachés nativas no requieren mbx.
Establece `enabled = false` para desactivar la configuración de cachés de
Mjolnir en las sesiones nuevas de la máquina. Los contenedores existentes
conservan sus montajes registrados hasta que se vuelven a crear.

Rust y C/C++ también usan el mbx 1.22.0 o posterior de la máquina. El mbx de los
contenedores necesita un host Linux y un sistema de archivos local con reflinks;
instálalo o actualízalo desde **Configuración › Preparación › Máquinas**. Las
compilaciones de Rust sin aislamiento conservan la configuración de Cargo
existente del host. En los proyectos C/C++, los lanzadores privados de `cmake`,
`make`, `gmake` y `ninja` usan `mbx exec`, incluido el paso de configuración de
CMake.
En los proyectos Autoconf, ejecuta `mbx exec ./configure` para que la
configuración registre los lanzadores de compilador en caché antes de ejecutar
`make`.
Cada sesión copia el ejecutable del host en `mbx`, dentro de su propio
directorio de worker, y el contenedor toma una instantánea de la configuración
de mbx del host en su propio directorio de control; el montaje de la caché compartida no contiene ninguno de los dos. Mjolnir comprueba la copia en el contenedor antes de agregar sus
lanzadores marcados de Cargo y `mbx`. Ambos se refrescan cuando el worker de la
sesión se lanza, se actualiza o se restaura, sin interrumpir los procesos en
ejecución.
En Configuración, abre **Máquinas → [máquina] → Cachés de compilación**, o busca
**mbx**, **cache** o **build cache**. La fila de la máquina muestra su estado
configurado y su presupuesto total; al abrirla se resuelven los valores
predeterminados reales del host y se informa de cualquier limitación de
compatibilidad. Consulta [Destinos de contenedor](/es/containers/)
para los requisitos previos de la caché.

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | no | activado para las herramientas compatibles y los sistemas de archivos locales | `false` ejecuta las sesiones de esta máquina sin la caché. |
| `tools_directory` | cadena de ruta | no | `~/.cache/mjolnir/build` en la máquina | Ruta absoluta en un sistema de archivos local para Go, Gradle, Turbo y Bazel. Independiente del directorio y del presupuesto de mbx. |
| `directory` | cadena de ruta | no | el directorio de caché nativo de mbx del host | Debe ser absoluta. Es una ruta de esa máquina, no del controlador. Las sesiones nuevas usan el directorio que indica el mbx nativo; un mbx ausente o demasiado antiguo no obtiene una caché de reserva. |
| `max_size` | cadena | no | la configuración nativa de mbx del host | Un tamaño de mbx como `100GiB`. Configura los límites en la máquina con mbx. |

Go comparte `GOCACHE` y agrega `-trimpath` a `GOFLAGS`, lo que hace que las
claves de la caché de paquetes no dependan de las rutas de las copias de
trabajo. Las sustituciones explícitas del entorno, incluida `-trimpath=false`,
prevalecen. Gradle usa un directorio personal de usuario privado para cada copia
de trabajo y solo comparte las salidas de las tareas. Se conservan las
propiedades de usuario y los scripts de inicialización existentes; la configuración
de caché del repositorio y `--no-build-cache` se siguen aplicando.
Turbo usa un `TURBO_CACHE_DIR` por proyecto. Los lanzadores de Bazel/Bazelisk
agregan un archivo rc privado con `build --disk_cache=...`; las opciones
explícitas de la línea de comandos tienen prioridad, y `--ignore_all_rc_files`
también desactiva esta configuración.

Nx 23.2 o posterior se encarga del uso compartido coordinado de artefactos y de
la base de datos en el `~/.nx` del host. Mjolnir monta ese directorio real en el
`HOME/.nx` del contenedor; el estado específico de cada copia de trabajo sigue
siendo privado. La imagen estándar usa
`HOME=/home/hel`; las imágenes de Docker personalizadas con otro directorio
personal deben declarar `HOME` en el entorno de su destino. Las sustituciones
existentes de la caché de Nx no se tocan y pueden excluirse del uso compartido
automático de Nx. Las versiones anteriores de Nx necesitan una actualización
para compartir entre clones independientes. Mjolnir nunca desactiva la
validación de la caché de Nx.

Estas cachés reutilizan salidas ya completadas. Cada herramienta gestiona su
propia retención y sus propios bloqueos; la configuración de tamaño y del planificador
de mbx no limita las cachés nativas. Las cachés de tareas requieren que las
entradas y salidas estén bien declaradas en el repositorio. Los almacenes de
caché persisten cuando se destruye una sesión. Las cachés privadas de
dependencias de Gradle no se comparten entre contenedores.

La tabla opcional `scheduler` controla el planificador de compilación compartido
de mbx:

```toml
[machines.builder.build_cache.scheduler]
cpus = 8
memory = "24GiB"
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `scheduler.cpus` | entero | no | sin definir (mbx usa las CPU lógicas que ve) | Debe ser un entero positivo. Establece el grupo de permisos de compilación de toda la máquina que comparten todas las compilaciones. |
| `scheduler.memory` | cadena | no | sin definir (mbx usa el 85 % de la memoria detectada, limitado por un límite de cgroup de Linux) | Un tamaño de mbx como `24GiB`, `24GB` o `1.5GiB`, o `none` para desactivar la ponderación por memoria. Es un presupuesto compartido de admisión de compilaciones, no un límite estricto de memoria. |

mbx comparte este grupo entre compilaciones independientes de la máquina. El
trabajo del compilador usa permisos según su demanda estimada de memoria, así
que una compilación puede usar más de un permiso. Configura los valores del
planificador en la configuración de mbx del host; Mjolnir no instala un mbx
privado ni crea una configuración de caché de reserva.

Una sección con todos los campos sin definir equivale a no tener sección.

La versión 14 elimina el interruptor global de la caché de compilación. Las
configuraciones anteriores con `[build_cache] enabled = false` se cargan con la
caché desactivada explícitamente en todas las máquinas locales y SSH
existentes, incluida la `local` implícita. Así se conserva la antigua
sustitución global incluso cuando una máquina pedía explícitamente la caché. El
siguiente guardado escribe esos ajustes de las máquinas y elimina la sección
global. Las máquinas agregadas después usan el valor predeterminado normal,
activado.

#### Caché de compilación compartida en Nitro

Los sandboxes de Nitro mantienen una caché mbx local del invitado. Establece
`remote = "s3://bucket/prefix"` en `[machines.<id>.build_cache]` para leer la
caché de una CI de confianza. El `remote_region` opcional toma de forma
predeterminada la región del host Nitro. Los hosts nuevos pueden usar
`mj ec2 create --runtime nitro --cpus <count> --memory-gib <GiB> --mbx-remote s3://bucket/prefix` con
`--mbx-remote-region` opcional para crear o reutilizar el perfil de instancia y
asociarlo.
Para un host existente, usa `aws ec2 associate-iam-instance-profile` y define
las claves de configuración. Un rol asociado manualmente necesita tanto
`s3:GetObject` limitado al prefijo de la caché como `s3:ListBucket` sin
condiciones sobre el bucket de la caché, para poder distinguir los objetos
inexistentes de los fallos de acceso. El proxy no atiende solicitudes de listado
del bucket. Usa `mj doctor` para comprobar el remoto.

El espacio de nombres toma de forma predeterminada el `owner/repository` de
GitHub, conservando las mayúsculas y minúsculas de `github`. Define
`mbx_namespace` en un repositorio de bundle para sustituirlo o para activar un
repositorio sin origen en GitHub. El espacio de nombres del repositorio
principal es el predeterminado del invitado, o el primer espacio de nombres
disponible si el principal no tiene ninguno. El invitado puede leer todos los
espacios de nombres de su bundle. El proxy usa el rol de instancia del host y
solo atiende lecturas en el enlace privado entre el invitado y el host. mbx
advierte de que este salto en HTTP sin cifrar no protege el tráfico de lecturas
o modificaciones en tránsito.

Concede escritura en S3 solo a una CI de confianza. En GitHub Actions, ejecuta
la compilación inicial solo en los push a la rama predeterminada protegida y
limita la política de confianza OIDC de AWS al repositorio, la referencia de la
rama y `event_name:push` mediante un subject personalizado. El entorno de la CI
usa:

```yaml
env:
  MBX_REMOTE_URL: s3://bucket/prefix
  MBX_REMOTE_NAMESPACE: ${{ github.repository }}
```

Consulta [Caché de compilación compartida en Nitro](/es/project-environments/#caché-de-compilación-compartida-en-nitro)
para la configuración del trabajo y de la confianza de IAM.

## Entornos de ejecución `[targets.<id>]`

Un entorno de ejecución indica cómo se ejecuta una sesión en una máquina: una
copia de trabajo bare, Podman, Docker o `container` de Apple. Todo entorno de
ejecución requiere un `kind` y nombra la máquina en la que se ejecuta; `machine`
vale `local` de forma predeterminada y se omite del archivo cuando es `local`.

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Valores aceptados |
| --- | --- | --- | --- | --- |
| `kind` | enumeración de cadenas | sí | ninguno | `bare`, `podman`, `docker`, `apple-container` o `nitro`. |
| `machine` | cadena | no | `"local"` | El id de una entrada `[machines.<id>]`, o `local`. |
| `enabled` | booleano | no | `true` | `false` mantiene configurado el entorno de ejecución, pero fuera de todos los selectores; el inicio, la reanudación y el traslado lo rechazan, y las sesiones en ejecución continúan. Solo se escribe cuando es `false`. La detección nunca agrega un tipo que su máquina ya tiene configurado, activado o no. |

Mjolnir comprueba lo que hay cuando arranca el tablero y cada vez que se abre el
selector de nueva sesión o de reanudación: este equipo directamente y cada
máquina SSH con una sola llamada SSH. Agrega cada tipo de entorno de ejecución
que una máquina ejecuta por primera vez y omite de los selectores cualquier
entorno de ejecución que haya desaparecido, nombrándolo bajo la lista.
La versión 19 agregó `enabled`; las compilaciones anteriores rechazan un archivo
de la versión 19.

`permissions` solo es válido en `bare`; definirlo en otro entorno de ejecución
es un error. La configuración de la caché de compilación solo es válida en una
máquina; definirla en un entorno de ejecución es un error.

### `bare`

```toml
[targets.localhost]
kind = "bare"
```

```toml
[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `permissions` | enumeración de cadenas | no; solo se acepta en una máquina SSH | `"guardian"` | `guardian` conserva las aprobaciones del harness; `yolo` desactiva las comprobaciones del sandbox y de aprobación. Con `yolo`, Muse también se ejecuta sin comprobaciones de permisos. Definirlo en `local`, donde el harness conserva sus aprobaciones configuradas, es un error. |

El asistente de nueva sesión pide un directorio de proyecto absoluto existente
en la máquina del entorno de ejecución. Un directorio bare local puede ser una
carpeta simple y no requiere Git. En `local`, los harness compatibles conservan
las aprobaciones configuradas porque no hay ningún límite de contenedor ni de
instancia; el guardián de Muse es la revisión automática de muse-acp; consulta
[Limitaciones de los harness](/es/profiles/#limitaciones-de-los-harness). En una máquina
SSH, el asistente pide por separado un directorio Git remoto absoluto
existente; cuando **Crear una copia de trabajo aislada** está marcada en la
revisión final, la nueva copia de trabajo se crea dentro del propio árbol `.mj/clones/` del repositorio. Para los hosts EC2, `mj ec2 create` configura un entorno de ejecución Podman persistente. Consulta
[SSH y SSH Podman](/es/ssh/) y [AWS EC2](/es/aws/).

La revisión necesita una copia de trabajo de Git con commits para capturar los
cambios. Una sesión en un directorio local sin ella se crea con la revisión
desactivada para esa sesión, y `mj new` imprime un aviso que lo indica;
`/review` explica que no puede capturar cambios.
Se requiere Git 2.39.5 o posterior en el controlador y en los destinos bare por
SSH. `mj doctor` comprueba ambas ubicaciones. La revisión previa al push no
puede revisar trabajo fusionado cuando Git es más antiguo.

### Campos comunes de los contenedores

`podman`, `docker`, `apple-container` y `nitro` aceptan los mismos campos de contenedor.

| Campo | Tipo TOML | Obligatorio | Valor predeterminado | Validación y comportamiento |
| --- | --- | --- | --- | --- |
| `image` | cadena | no | la imagen del proyecto o `ghcr.io/brokkai/mjolnir/session-base:latest` | Una referencia no vacía fija la imagen de la sesión. |
| `pull_policy` | enumeración de cadenas | no | `"auto"` | `auto`, `always`, `newer`, `missing` o `never`. |
| `platform` | cadena | no | sin definir (selección del entorno de ejecución) | Plataforma de la imagen, como `linux/amd64` o `linux/arm64`; también determina la arquitectura de worker necesaria cuando se puede reconocer. |
| `cpus` | cadena | no | sin definir (sin sustitución en la plantilla) | Valor de CPU del entorno de ejecución, por ejemplo `"8"`. La selección por sesión puede sustituirlo. Consulta más abajo la prioridad de los tamaños. |
| `memory` | cadena | no | sin definir (sin sustitución en la plantilla) | Valor de memoria del entorno de ejecución, por ejemplo `"32g"`. La selección por sesión puede sustituirlo. Consulta más abajo la prioridad de los tamaños. |
| `memory_hard_limit` | booleano | no | false en Docker y Podman, true en los contenedores de Apple y en Nitro | Exigir un presupuesto conocido con RAM suficiente para iniciar un contenedor. Nitro usa un grupo de memoria fijo y requiere que este ajuste siga activado. |
| `environment` | tabla de cadenas o referencias | no | vacía | Entorno que se coloca dentro del contenedor del destino. Los valores aceptan las mismas formas que los de un perfil; consulta [Secretos](#secretos-secretstoml). Las claves no pueden estar vacías ni contener `=`. |
| `workspace_storage` | tabla | no | `{ kind = "podman-volume" }` | Podman acepta todas las variantes. Docker y Apple container rechazan las variantes no predeterminadas. |

El tamaño del contenedor de una sesión procede de la primera de estas fuentes que
se aplique: un tamaño indicado para esa sesión (una opción o el selector de
tamaño), los `cpus` y `memory` del bundle, los `cpus` y `memory` del destino
descritos arriba, el último tamaño guardado para el host y, por último, 4 CPU y
8 GiB. El resultado se limita a lo que informa el host.
Un tamaño de bundle o de destino necesita los dos campos definidos; un tamaño
guardado para el host nunca sustituye un tamaño escrito en este archivo.

El esquema comprueba que `image` no esté vacío, pero deja la sintaxis de la CPU,
la memoria y la plataforma al entorno de ejecución seleccionado. Una clave que
una tabla de destino no usa se ignora, y el registro del daemon la nombra una
vez. El `environment` del perfil y el `environment` del destino
son distintos: los valores del perfil configuran el harness y los comandos del
perfil, mientras que los valores del destino se convierten en variables de
entorno del contenedor.

Comportamiento de la política de descarga:

- `auto` arranca a partir de una imagen existente y solo la descarga cuando no
  está. El daemon refresca en segundo plano las etiquetas móviles elegibles de
  Podman, Docker y Apple container.
  Las etiquetas con versión, las referencias por digest y las imágenes locales
  siguen fijadas o en caché.
  Apple container resuelve `auto` durante el aprovisionamiento.
- `always` y `newer` solicitan un refresco en el momento del inicio;
  Docker trata `newer` como `always` porque no tiene un modo específico de solo
  versiones más recientes.
- `missing` solo descarga cuando no existe ninguna copia local.
- `never` requiere una copia local.

La tabla de almacenamiento del espacio de trabajo de Podman se puede escribir en
línea:

```toml
workspace_storage = { kind = "podman-volume" }
# workspace_storage = { kind = "container-layer" }
# workspace_storage = { kind = "host-helper", root = "/srv/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-workspace-helper"] }
```

El `kind` de la tabla en línea es una enumeración de cadenas obligatoria:

| Valor de `kind` | Campos adicionales y tipos TOML | Validación y comportamiento |
| --- | --- | --- |
| `podman-volume` | ninguno | Predeterminado; un volumen de Podman con nombre respalda `/workspace`. |
| `container-layer` | ninguno | Guarda `/workspace` en la capa desechable del contenedor. |
| `host-helper` | `root` (cadena de ruta), `helper` (matriz de cadenas) | Ambos campos son obligatorios. `root` debe ser absoluta. `helper` debe contener al menos un argumento no vacío. El programa auxiliar es dueño del ciclo de vida del almacenamiento del host. |

Consulta [Destinos de contenedor](/es/containers/) e
[Imágenes personalizadas](/es/custom-images/) para el comportamiento del entorno
de ejecución.

### `podman`

```toml
[targets.podman]
kind = "podman"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"
workspace_storage = { kind = "podman-volume" }

[targets.podman.environment]
EXAMPLE = "value"
```

Se aceptan todos los campos comunes de los contenedores, y `workspace_storage`
admite las tres variantes de Podman. Un destino Podman local ejecuta Podman sin
root en Linux, incluido WSL2, y en Windows nativo mediante la conexión sin root de una máquina Podman. En macOS, usa Docker o Apple container. En una
máquina SSH Linux, el contenedor y cualquier volumen del espacio de trabajo
están en ese host, así que los orígenes de los directorios adicionales son
rutas de ese host y no del controlador. Siempre
ejecuta el harness sin restricciones dentro del límite del contenedor. Consulta
[Podman](/es/podman/) y [SSH y SSH Podman](/es/ssh/).

```toml
[targets.remote-podman]
kind = "podman"
machine = "builder"
```

### `docker`

```toml
[targets.docker]
kind = "docker"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.docker.environment]
EXAMPLE = "value"
```

Se admiten todos los campos comunes salvo un `workspace_storage` no
predeterminado, en esta máquina o en una máquina SSH. Consulta
[Docker](/es/docker/).

### `apple-container`

```toml
[targets.apple]
kind = "apple-container"
pull_policy = "auto"
platform = "linux/arm64"
cpus = "8"
memory = "32g"

[targets.apple.environment]
EXAMPLE = "value"
```

Se admiten todos los campos comunes salvo un `workspace_storage` no
predeterminado. Con `machine = "local"`, el contenedor se ejecuta en este Mac;
con una máquina `ssh`, se ejecuta en ese Mac remoto con Apple silicon, que debe
tener macOS 26 o posterior. Consulta
[Apple container](/es/apple-container/).

### `nitro`

```toml
[machines.ec2]
kind = "ssh"
host = "ec2-host.example.com"

[targets.nitro]
kind = "nitro"
machine = "ec2"
cpus = "4"
memory = "8g"
```

Una sesión se ejecuta en su propia microVM de Firecracker (un AWS Nitro Sandbox)
en un host EC2 al que se llega por SSH; `machine` debe nombrar una máquina
`ssh`, y `mj ec2 create --runtime nitro` escribe las dos tablas. Se admiten
todos los campos comunes salvo un `workspace_storage` no predeterminado, pero un
sandbox no puede adjuntar directorios del host ni compartir la caché de
compilación mbx del host: una sesión que los pide arranca sin ellos y lo indica.
La RAM es un límite estricto, tomado del grupo de memoria que el host reservó al
arrancar.

Compila las imágenes de Nitro para la arquitectura del host. La sesión se
ejecuta como root en el invitado. El host descarga con crane como root. Para un
registro privado, inicia sesión con
`ssh host sudo crane auth login <registry> -u <user> --password-stdin`,
sustituyendo el host, el registro y las credenciales.

`mj ec2 create` precarga la imagen base más las imágenes de bundle asignadas para
la plataforma del host. Tras un refresco correcto, el host Nitro recupera
el espacio de las imágenes obsoletas y conserva los discos que usan los
sandboxes conservados y los reemplazos de raíz preparados.

### Archivos escritos antes de la versión 12

Antes de la versión 12, una sola tabla `[targets.<id>]` fusionaba la máquina y
el entorno de ejecución, con tipos llamados `local-bare`, `local-podman`,
`local-docker`, `apple-container`, `ssh-bare`, `ssh-podman`, `ssh-docker` y
`aws-ec2`.
Mjolnir sigue leyendo un archivo así cuando su `version` es 11 o inferior:
deduce las máquinas, mueve el `build_cache` de cada contenedor a la máquina a
la que pertenece y escribe la nueva forma en el siguiente guardado. Un archivo
que indica `version = 12` o posterior debe usar los nuevos tipos; uno antiguo se
rechaza indicando lo que hay que escribir en su lugar.

## Ejemplo completo y compacto

Este ejemplo contiene las secciones que necesitan la mayoría de las
instalaciones. Agrega otros tipos de máquina y de entorno de ejecución a partir
de los ejemplos anteriores en lugar de mezclar campos entre variantes.

```toml
version = 25

[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true

[[review.reviewers]]
model = "claude-haiku-4.5"
effort = "high"

[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex"

[profiles.claude-review]
kind = "claude"
home = "/home/me/.claude"

[bundles.product]
primary_repo = "product"

[[bundles.product.repositories]]
id = "product"
github = "acme/product"
destination = "product"

[machines.local.build_cache]
max_size = "100GiB"

[targets.localhost]
kind = "bare"

[targets.podman]
kind = "podman"
pull_policy = "auto"
```

## Sustituciones de procesos y rutas

Estas variables afectan al controlador en ejecución o a sus procesos auxiliares.
Defínelas en el entorno que inicia el daemon y luego ejecuta
`mj daemon restart`.

| Variable | Finalidad |
| --- | --- |
| `MJ_CONFIG_DIR` | Directorio que contiene `config.toml`. |
| `MJ_DATA_DIR` | Directorio que contiene el almacén SQLite, los archivos de recuperación, los registros, el estado del visor, los diagnósticos y la memoria de proyecto. |
| `MJ_WORKER_BINARY` | Binario exacto del worker; es la sustitución de worker de mayor prioridad y debe nombrar un archivo. |
| `MJ_WORKER_DIR` | Directorio que contiene workers portables de Linux con el nombre de su arquitectura. |
| `MJ_WORKER_URL` | Plantilla de URL de worker de reserva; `{target}` se expande al triplete de destino. Requiere `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Digest hexadecimal de 64 caracteres obligatorio para `MJ_WORKER_URL`. |
| `MJ_VOICE_WORKER` | Ruta del programa auxiliar de dictado local. |
| `MJ_INSTANCE` | Nombre de la instancia; mismo efecto que `--instance`. |
| `MJ_SSH_CONTROL_MASTER` | Define `0` para desactivar el uso compartido de conexiones SSH (ControlMaster) con fines de diagnóstico. Mjolnir averigua cuántas sesiones lleva cada conexión compartida a partir del rechazo del servidor y no tiene ningún ajuste para ello; consulta la [guía de SSH](/es/ssh/#compartir-conexiones-por-host). |
| `MJ_DEV_RESTART_STALE_DAEMON` | Cuando se define con cualquier valor, un cliente reinicia un daemon en ejecución cuyo ejecutable se reemplazó, o cuyos workers de desarrollo cambiaron, desde que arrancó, salvo que la compilación del daemon sea más reciente que la del cliente. Para copias de trabajo de desarrollo. |
| `MJ_TURN_STALL_TIMEOUT_MS` | Milisegundos de silencio del harness, sin ninguna llamada a herramienta abierta, tras los cuales el worker termina el turno con el motivo `harness_inactive`. Desactivado salvo que se defina con un valor positivo. |
| `MJ_TURN_TOOL_STALL_TIMEOUT_MS` | Milisegundos que puede ejecutarse una llamada a herramienta antes de que el worker termine el turno de la misma forma. Desactivado salvo que se defina con un valor positivo. |
| `MJ_GITHUB_CLI_BIN` | Ruta o nombre de comando de la CLI de GitHub que se usa para leer tokens. |
| `RUST_LOG` | Filtro de trazas/registros para los procesos de Mjolnir. |
| `GH_TOKEN`, `GITHUB_TOKEN` | Origen del token de GitHub, comprobado en ese orden antes de `gh auth token`, para los clones privados y la sincronización de las sesiones activas no locales cuando no hay configurada ninguna sustitución del token de sesión ni ninguna App. |
| `GIT_SSH_COMMAND` | Sustituye el comando SSH no interactivo de Mjolnir para el Git que ejecuta el daemon para llegar a un remoto: la caché de clones, las comprobaciones de la base de los puntos de control, las comprobaciones de árboles de trabajo gestionados y de publicación en este equipo, y la lectura del origen de un traslado. El Git que se ejecuta en un destino sigue la configuración SSH propia de ese destino. |

La búsqueda del worker comprueba `MJ_WORKER_BINARY`, `MJ_WORKER_DIR`, los
workers empaquetados o situados junto al binario, el `mj-worker` nativo que
acompaña a un entorno de ejecución bare en esta máquina y, por último, la URL de
reserva verificada.
El instalador normal de las versiones ya proporciona las dos arquitecturas
compatibles de workers portables de Linux.

Las variables del directorio personal de los harness influyen en la detección
automática del primer inicio y en **Detectar perfiles** de Configuración. Los
perfiles existentes conservan sus directorios personales configurados:

| Harness | Variable de detección | Directorio personal habitual |
| --- | --- | --- |
| Codex | `CODEX_HOME` | `~/.codex` |
| Claude Code | `CLAUDE_CONFIG_DIR` | `~/.claude` |
| Kimi Code | `KIMI_CODE_HOME` | `~/.kimi-code` |
| Grok Build | `GROK_HOME` | `~/.grok` |
| Muse Code | `XDG_CONFIG_HOME` (directorio padre del directorio personal) | `~/.config/muse` |
| OpenCode | `XDG_CONFIG_HOME` (directorio padre del directorio personal) | `~/.config/opencode` |
| DSH | `DSH_ACP_DATA_DIR` | `~/.dsh` |

El instalador de versiones acepta por separado `MJOLNIR_INSTALL_DIR` (que tiene
preferencia sobre `INSTALL_DIR`), `MJOLNIR_GITHUB_OWNER`, `MJOLNIR_VERSION`,
`GITHUB_TOKEN` y `PROFILE`. Consulta [Instalar Mjolnir](/es/install/).

## Datos que no están en `config.toml`

El directorio de datos de la plataforma, o `MJ_DATA_DIR`, contiene el estado
operativo:

- `mj.sqlite3` para las sesiones, los espacios de trabajo, los borradores, las
  fronteras de lectura, las elecciones de recursos recordadas y el historial de
  prompts;
- `sessions/` para los archivos de recuperación;
- `projects/<project-key>/memory/` para la memoria de proyecto canónica;
- `logs/` y `daemon.log` para los registros;
- `daemon.json` para la detección del daemon;
- `api-token`, `phone-cookie-key` y `phone-cookie-revocations.json` para las
  credenciales de la API y del visor y los registros de cierre de sesión; y
- `diagnostics/` para los informes de diagnóstico.

Las réplicas de las sesiones se sincronizan con la memoria de proyecto canónica
en los puntos de control mediante una fusión a tres bandas línea por línea,
incluidas las eliminaciones. Si varias sesiones cambian las mismas líneas, un
modelo auxiliar disponible las fusiona; si no lo hay, gana la sesión que se
está fusionando. Mjolnir no crea ninguna carpeta de conflictos.

Claude Code usa la memoria de proyecto nativa. Los demás harness leen y escriben
su réplica de sesión directamente con sus propias herramientas de archivos; el
contexto de inicio les da su ruta y describe la convención del índice
`MEMORY.md`.

No edites a mano la base de datos ni los archivos del daemon. Usa la TUI, el
visor y los comandos de la [referencia de la CLI](/es/cli-reference/). Consulta
[Durabilidad y recuperación](/es/durability/) antes de mover o eliminar archivos
de sesiones.

## Telemetría `[telemetry]`

```toml
[telemetry]
enabled = false
```

La recopilación de informes de errores está desactivada por defecto. Los cambios surten efecto al reiniciar el daemon. `DO_NOT_TRACK` y `CI` también pueden desactivar la recopilación.
