---
title: Agente ACP
description: Ejecutar Mjolnir como el agente con el que habla un programa, para que un cliente ACP obtenga sesiones gestionadas en destinos locales, de contenedor, SSH y EC2.
sourceHash: "5384b83425bd"
---

`mj acp` hace que Mjolnir parezca un agente de código para cualquier programa
que hable el [Agent Client Protocol](https://agentclientprotocol.com/). El
programa inicia `mj acp` en lugar de un harness como `codex` o
`claude-agent-acp`, y cada sesión que crea es una sesión de Mjolnir: se ejecuta
en un destino configurado, aparece en `mj sessions` y en el visor web, se indexa
para la búsqueda y se puede dirigir, guardar en un punto de control y reanudar
como cualquier otra.

Esto es para programas que dirigen un agente por sí mismos: un planificador, un
bot o un editor que acepta un comando de agente personalizado. Si diriges los
agentes a mano, lo que buscas es la [interfaz del terminal](/es/terminal-surface/).

## Iniciarlo

Apunta el comando de agente del programa a `mj acp`:

```text
mj acp --workspace <name> [--profile <id>] [--target <id>] [--bundle <id>]
       [--on-exit keep|suspend|destroy]
```

| Opción | Significado |
| --- | --- |
| `--workspace <name>` | El espacio de trabajo en el que se crean las sesiones. Obligatoria: cada sesión vive en un espacio de trabajo que listan el tablero y el visor web. Sin ella, `mj acp` sale de inmediato y lista los espacios de trabajo y cómo crear uno (`mj workspaces create <name>`). Un nombre que no tiene ningún espacio de trabajo se rechaza de la misma manera al inicio; se comprueba contra los espacios de trabajo del daemon en ejecución o, cuando no hay ningún daemon en ejecución, contra los guardados, de modo que no se inicia ningún daemon solo para rechazarlo. |
| `--profile <id>` | El [perfil](/es/profiles/) cuya cuenta y cuyo harness ejecutan la sesión. Si se omite, se usa tu valor predeterminado guardado. |
| `--target <id>` | El [destino](/es/targets/) en el que se ejecuta la sesión: esta máquina, un contenedor, un host SSH o una instancia EC2. Si se omite, se usa tu valor predeterminado guardado. |
| `--bundle <id>` | El [bundle](/es/workspaces-bundles/) que se aprovisiona en un destino gestionado. Sin él, el directorio de trabajo que envía el cliente se convierte en el proyecto, que es lo que necesita un destino local. |
| `--on-exit <policy>` | Lo que les ocurre a las sesiones que creó este proceso cuando sale: `keep` (el valor predeterminado), `suspend` o `destroy`. Consulta [Cuando el programa sale](#cuando-el-programa-sale). |

`--workspace` es obligatoria. Las demás opciones son opcionales, y una omitida
se resuelve igual que la resuelve `mj new`:

```sh
mj workspaces create editor
mj acp --workspace editor
mj acp --workspace editor --profile codex-work --target builder --bundle product
```

El comando aparece en `mj --help`. Se conecta a tu daemon y lo inicia si no está en ejecución, por lo que
la primera sesión puede tardar un momento mientras arranca el daemon. `mj api-info`
informa del daemon al que llegó.

Para iniciar el repositorio principal de un bundle en un commit completo
registrado, sobre una nueva rama privada:

```sh
mj acp --workspace town --profile codex-work --target builder --bundle product \
  --at 0123456789abcdef0123456789abcdef01234567 \
  --branch town/run-123
```

`--at` requiere `--bundle` y siempre hace checkout del repositorio principal del
bundle; los demás repositorios usan sus valores predeterminados. Omitir
`--branch` deja HEAD separado. `--base <revision>` establece otra base para el
diff; su valor predeterminado es `--at`. Sin `--at`, `--branch` indica una rama
existente de la que hacer checkout. Consulta el
[contrato de creación de sesiones](/es/api-reference/#create-a-session) para la
semántica de los fallos, los reintentos y los recibos. `session/new` espera a la
preparación e informa de un fallo antes de que pueda ejecutarse un prompt. El ID
de sesión que devuelve cuando tiene éxito es el ID de sesión de Mjolnir, que se
puede usar con el endpoint HTTP de la sesión para leer los valores conservados de
`at`, `branch` y `base`. La propiedad y `--on-exit` también se aplican a las
sesiones cuya preparación sigue en curso o ha fallado; crear una sesión a través
de HTTP no permite que otro adaptador se conecte a ella.

## En qué se convierte una sesión

`session/new` crea una sesión de Mjolnir normal y responde con su id, de modo que
el id que ve el cliente es el id que imprime `mj sessions`. La sesión no tiene
nada de especial por haberla iniciado un programa: es duradera, se guarda en
puntos de control, aparece en el visor y su transcripción se puede buscar en el
índice de sesiones. [Ciclo de vida de las sesiones](/es/sessions/) explica cómo
explorar, suspender, reanudar y exportar una.

La respuesta espera a que termine el aprovisionamiento y a que el worker esté
listo para el primer prompt. Por eso, un lanzamiento lento de contenedor o por
SSH puede mantener `session/new` pendiente durante varios minutos. Un
lanzamiento fallido devuelve un error con el id de la sesión y su causa; un
lanzamiento que sigue pendiente después de diez minutos devuelve un error que
indica la sesión que hay que inspeccionar. Las demás solicitudes ACP y las
desconexiones del consumidor siguen respondiendo durante esta espera.

El id del cliente es también la única clave que necesita. Un prompt solo puede
indicar una sesión creada por el mismo proceso `mj acp`, por lo que un cliente no
puede dirigir sesiones que casualmente vivan en el mismo daemon.

## Métodos compatibles

| Método ACP | Qué hace este agente |
| --- | --- |
| `initialize` | Responde con ACP v1 y no declara ninguna capacidad opcional. |
| `session/new` | Crea una sesión de Mjolnir y devuelve su id. |
| `session/prompt` | Ejecuta un turno, emite la respuesta del turno y responde con un motivo de detención. |
| `session/cancel` | Interrumpe el turno; el prompt responde `cancelled`. |
| `session/update` | La única notificación que envía este agente, que lleva el mensaje final del turno como un `agent_message_chunk`. |

Esto queda deliberadamente fuera:

- **Ningún método de autenticación.** El inicio de sesión corresponde al perfil
  en el controlador; ejecuta allí `mj login --profile <id>`.
- **Ninguna solicitud `fs/*` ni `terminal/*` al cliente.** El espacio de trabajo,
  el shell y los archivos pertenecen al propio worker de la sesión en su destino,
  por lo que nunca se pide al cliente que los proporcione, y eso es lo que hace
  posible ejecutar en un lugar distinto de la máquina del cliente.
- **Ningún modo de sesión ni opción de configuración.** El modelo y el esfuerzo
  de razonamiento todavía no se pueden seleccionar a través de esta interfaz;
  establécelos después en la sesión desde una interfaz que pueda cambiarlos.
- **Ningún streaming.** La respuesta llega como un único mensaje cuando termina
  el turno, en lugar de token a token.

Un prompt aporta su texto. Los adjuntos y los enlaces a recursos se ignoran en
lugar de rechazarse, porque un enlace a un recurso nombra algo del espacio de
trabajo en el que ya se ejecuta la sesión, y su agente puede leerlo directamente.
Un prompt que no lleva ningún texto se rechaza, ya que no habría nada que
ejecutar.

## Cómo termina un turno

| El turno | El motivo de detención que ve el cliente |
| --- | --- |
| terminó | `end_turn` |
| lo canceló el cliente, o se interrumpió | `cancelled` |
| falló, alcanzó un límite de cuota, agotó el tiempo de espera o su sesión se detuvo | `refusal` |

Solo un turno terminado informa de `end_turn`. Un programa que trata `end_turn`
como un éxito depende de ello, por lo que un turno fallido o limitado por la
cuota nunca se disfraza de turno terminado.

Un turno que se detiene para hacer una pregunta al cliente se trata de otra
forma, porque este adaptador no tiene a ninguna persona a quien preguntar.
Mjolnir interrumpe el turno y responde al prompt con un error que indica la
pregunta, de modo que el programa falla de forma visible con un motivo en lugar
de esperar una respuesta que nunca llegará.

## Cuando el programa sale

El adaptador sale cuando el programa cierra su extremo de la tubería. Cualquier
turno que siga en ejecución se interrumpe primero, porque ya nada puede
observarlo ni dirigirlo. Lo que les ocurre después a las sesiones lo decide la
política de salida, y la política abarca todas las sesiones que creó este
proceso `mj acp`, terminaran como terminaran sus turnos: terminados, rechazados,
fallidos, cancelados o cortados al cerrarse la tubería.

| `--on-exit` | Cada sesión queda | Úsala para |
| --- | --- | --- |
| `keep` (predeterminada) | exactamente como estaba, activa en su destino | un programa cuyas sesiones revisa después una persona |
| `suspend` | guardada en un punto de control, con su worker y su destino liberados; `mj resume --session <id>` la recupera | un planificador que quiere conservar sus ejecuciones sin que sigan en marcha |
| `destroy` | con el entorno y el archivo de recuperación eliminados; la conversación indexada en el índice del historial; la rama de origen heredada conservada | un planificador de un solo uso que toma su respuesta del turno |

Un planificador de un solo uso —uno que inicia `mj acp` para un único prompt, lee
la respuesta y sale— debe usar `destroy`, o `suspend` si una persona puede
querer mirar una ejecución más adelante. Con `keep`, un planificador así deja
detrás de cada ejecución una sesión activa, un worker y un espacio de trabajo, y
no le queda ningún id con el que limpiarlos una vez que el adaptador ha
desaparecido.

`suspend` y `destroy` esperan a que el daemon termine, por lo que el adaptador
puede tardar unos minutos en salir después de cerrarse la tubería: una
suspensión guarda primero un punto de control del espacio de trabajo. Un
programa debe cerrar la entrada estándar y luego esperar a que el proceso salga,
en lugar de matarlo. `SIGTERM`, `SIGINT` y `SIGHUP` también ejecutan la
política; `SIGKILL` no puede, y deja las sesiones como lo haría `keep`. Con
`keep`, una señal termina el adaptador en el punto en que esté, como siempre.

`destroy` espera a que un turno interrumpido se detenga antes de eliminar una
sesión. Un turno que no se detiene en un minuto no se destruye, de modo que no se
elimina ningún trabajo mientras todavía se está escribiendo.

El adaptador sale con el estado 0 cuando todas las sesiones se retiraron como se
pidió. Cuando alguna no se retiró —el daemon se negó, la operación falló o no
terminó a tiempo—, el adaptador sale con un estado distinto de cero y un error
en la salida de error estándar que indica cada una de esas sesiones, qué salió
mal y el estado en que quedó. Se rechaza la suspensión
de un clon cuyo trabajo de Git no se ha verificado como enviado con push, ya que
liberarlo podría perder ese trabajo; `mj suspend --session <id> --acknowledge-unpublished-work`
lo libera una vez que lo hayas comprobado. Una suspensión fallida deja la sesión activa, y una sesión
que no se destruyó sigue ahí; en ambos casos, `mj sessions --session <id>`
la muestra y `mj suspend` o `mj destroy` lo reintenta. Una creación todavía en
curso cuando el programa se va se espera, de modo que su sesión también se
retira; una creación que el daemon rechazó no creó ninguna sesión, así que no
hay nada que retirar. Un adaptador que no creó ninguna sesión porque se rechazó
`session/new`, por ejemplo por un espacio de trabajo desconocido, sale con un
estado distinto de cero y ese rechazo en la salida de error estándar. Una
solicitud rechazada llega al programa como un error JSON-RPC cuyo `message` es
el propio rechazo.

Las sesiones conservadas o suspendidas son duraderas: un turno interrumpido por
el cierre de la tubería deja una sesión que `mj` puede reanudar, y el trabajo
que había guardado en un punto de control sigue ahí. Consulta
[Durabilidad y recuperación](/es/durability/).
