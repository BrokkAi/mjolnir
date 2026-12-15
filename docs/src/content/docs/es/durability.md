---
title: Durabilidad y recuperación
description: Conocer cómo los diarios, los puntos de control, la detención y la reanudación, la supervivencia de los workers, la adopción de huérfanos y las actualizaciones protegen una sesión de Mjolnir.
sourceHash: "d65abb98e10d"
---

Mjolnir separa una sesión lógica del destino que la ejecuta en ese momento. El
worker del lado del destino hace duradera la actividad actual; un archivo de
recuperación verificado permite al controlador recrear la sesión después de que
ese destino se detenga o se pierda.

Son capas complementarias. Un worker activo tiene el diario y la cola más
recientes. Un archivo de recuperación es el punto más reciente que conserva el
controlador a partir del cual se puede construir un nuevo destino. El trabajo
posterior a ese archivo solo se puede recuperar mientras existan el destino
original y el almacenamiento de su worker.

## El diario del lado del destino

Cada worker de sesión es dueño de un diario de eventos ordenado, de solo anexado, y de una
instantánea operativa compacta en su destino. Los comandos y las observaciones se
vuelven duraderos allí antes de que el worker los confirme. Eso incluye los prompts
en cola, así que un prompt aceptado detrás de un turno activo no depende de que haya
un terminal o una conexión web abiertos.

Los registros del diario llevan un ordinal y un resumen criptográfico de su contenido. Al
iniciarse, el worker carga su instantánea duradera, valida y reproduce solo el tramo
final acotado tras un fallo que la sigue, y sirve el historial más antiguo desde los
segmentos del diario cuando el controlador lo pide. Los registros actuales de Mjolnir 2
son autodescriptivos: el resumen de cada registro verifica ese registro, mientras que
las fronteras ordenadas demuestran qué prefijo exacto ha aceptado un controlador o un
punto de control. Los registros encadenados heredados siguen siendo legibles, pero la
documentación nueva no debe tratar el diario actual como una única cadena de
hashes.

El controlador materializa los eventos del diario en su base de datos local de sesiones y
confirma una frontera verificada. Los workers actuales pueden entonces descartar el
historial del diario hasta esa confirmación. Los recibos de reintento de traslado y las
pruebas de uso de la sesión nativa tienen su propia retención duradera y no requieren
conservar todo el diario. Los workers más antiguos mantienen su política de retención
condicionada a los puntos de control hasta que se actualizan.

## El trabajo en cola continúa en orden

El worker promueve los prompts en cola de uno en uno, en el orden en que se
aceptaron. Cerrar la TUI con `prefix+q`, cerrar una pestaña del navegador o detener el
daemon controlador no convierte esos prompts aceptados de nuevo en borradores del
lado del cliente.

La cola espera detrás de un prompt activo, un cambio de configuración, una barrera de
punto de control o una operación de cierre. El trabajo iniciado por el agente y los
comandos en segundo plano también cuentan como trabajo activo; Mjolnir no declara
inactiva una sesión simplemente porque el último prompt del usuario parezca completo.

## Los objetivos de Codex entre reinicios

Un `/goal` activo mantiene ocupada la sesión entre los turnos nativos, incluso después de que
termine el prompt inicial. Las actualizaciones automáticas del worker y las exportaciones
de bundles en vivo esperan hasta que el objetivo se pausa o termina. Los workers más
antiguos que no pueden informar del estado del objetivo no se reemplazan automáticamente.

Tras un reinicio de recuperación inevitable, Mjolnir observa cualquier continuación nativa
y reanuda un objetivo activo que haya quedado sin actividad sin restablecer su presupuesto ni su uso.
Los objetivos pausados, bloqueados, limitados, completados y borrados siguen inactivos.

Un **Reiniciar** o **Reanudar** explícito pausa un objetivo activo antes de abrir la
sesión nativa. Usa el indicador de pregunta **!** para responder a **¿Reanudar este objetivo?**
en el área del prompt. Elegir **Mantener en pausa** o cancelar lo deja en pausa.
Si hay que sustituir un modelo guardado, elige ese modelo antes de reanudar el objetivo.

## Qué contiene un punto de control de recuperación

Una barrera de punto de control espera a que terminen los comandos anteriores con efectos y
cualquier turno iniciado por el harness. Una vez admitida, congela brevemente el nuevo
despacho ACP en una frontera de eventos concreta mientras Mjolnir captura el estado
necesario para un archivo coherente.

El archivo incluye:

- la transcripción canónica y el estado de la sesión en la frontera capturada;
- los prompts en cola y los cambios de configuración en cola;
- el delta con commit de cada repositorio y los cambios preparados y sin preparar en archivos con seguimiento (añade primero los archivos sin seguimiento a Git; los ignorados no se conservan);
- un conjunto de artefactos de la sesión nativa del harness seleccionado, incluidos en una lista de permitidos,
  entre ellos el objetivo de Codex seleccionado y su presupuesto y contabilidad; y
- manifiestos que describen la sesión, el bundle, la procedencia del destino, las versiones y
  los hashes de la carga útil.

Las credenciales y la configuración del harness se excluyen de los artefactos nativos del
punto de control. Se vuelven a proporcionar desde el perfil seleccionado del lado del controlador
cuando se reanuda un destino. Los orígenes de repositorio que contienen credenciales incrustadas
también se rechazan o se ocultan en el límite del archivo.

Los puntos de control protegen los espacios de trabajo del proyecto. Los paquetes instalados, el resto del
directorio personal del usuario del destino, `/tmp`, las capas del contenedor y otros archivos fuera del
espacio de trabajo del proyecto declarado son efímeros. Los directorios adjuntos no
sustituyen al almacenamiento del espacio de trabajo del proyecto; copia los resultados duraderos en un
repositorio del proyecto o haz push de ellos a un remoto.

### Archivos temporales y recuperación de EC2 S3

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contiene archivos temporales grandes, evidencias y recibos. Está excluido de Git y de los espejos de puntos de control del daemon. Mover a otra máquina lo transfiere directamente; Suspender lo descarta después de la confirmación para descartar keep.

En destinos EC2 Spot, `.mj/keep` se sincroniza con S3 de forma predeterminada; en otros destinos EC2, actívala con `keep_s3 = true` (la opción de configuración del destino EC2; Automático la activa en Spot) o `mj ec2 create --keep-s3`. El bucket predeterminado, `mj-keep-<account-id>-<region>`, se crea cuando se necesita, con acceso público bloqueado, cifrado predeterminado AES-256, versionado desactivado y una regla que cancela las cargas multiparte incompletas tras un día. Cámbialo con `keep_bucket = "s3://bucket[/prefix]"` o `--keep-bucket s3://bucket[/prefix]`; usa `keep_bucket = "off"` o `--keep-bucket off` para desactivar la sincronización, incluso en Spot.

El daemon firma previamente URL de corta duración con sus credenciales de AWS y las envía por el relay SSH; no se requiere un rol de IAM para la instancia. El worker carga los archivos modificados directamente a S3 al conectar el worker, terminar un turno, cambiar una referencia o commit de Git y recibir un aviso de interrupción Spot, con cargas multiparte por encima de 16 MiB; el daemon completa esas cargas y elimina las claves borradas. Tras la pérdida del host EC2, el reemplazo automático o `mj resume` en cualquier destino descarga los archivos guardados y verifica su SHA-256 antes de iniciar el worker. Si falla la descarga o la verificación, Reanudar se interrumpe antes de iniciar el worker, impidiendo que un directorio vacío sobrescriba S3. La barrera por pérdida de Spot conserva el prefijo; Suspender o Destruir intencionalmente, o Mover a un destino sin la misma configuración de keep en S3, elimina el prefijo de la sesión y las cargas multiparte incompletas.

## Verificación antes del desmontaje

El destino construye el archivo e informa de su SHA-256. Tras la transferencia, el
controlador compara los bytes recibidos con ese resumen, valida la estructura del archivo
y el hash de cada carga útil, y registra la frontera exacta del diario y el
resumen de la frontera que cubre. La restauración realiza la misma verificación de estructura y de carga útil
antes de modificar nada en el lugar de destino.

Solo un archivo instalado y verificado correctamente hace avanzar el límite inferior de recuperación
del worker. Si la exportación, la transferencia, la verificación o la persistencia fallan, el archivo
anterior se mantiene y el destino activo sigue siendo utilizable. Mjolnir no
elimina un destino simplemente porque se haya intentado un punto de control.

## Guardar un punto de control de recuperación

Suspender guarda un punto de control de recuperación verificado antes de liberar el entorno.
Las sesiones en ejecución publican puntos de control incrementales en vivo en el almacén local `session-mirrors/` del daemon al conectar el worker, terminar un turno, cambiar una referencia o commit de Git, recibir un aviso de interrupción de EC2 Spot y suspender explícitamente. El trabajo posterior al último espejo publicado todavía puede perderse si desaparece el destino. El comando explícito de punto de control se ha eliminado.

El traslado, el reinicio del agente y la exportación de una sesión activa como bundle siguen usando sus
rutas de punto de control existentes. Si el disco de un destino se pierde de forma permanente, el trabajo realizado desde
el último punto de control guardado se pierde con él; los reinicios del daemon y los fallos del worker
siguen recuperándose a partir del diario duradero del worker mientras el disco sobreviva.

## Desconectar, suspender, destruir y reanudar son cosas distintas

**Desconectar** cierra solo el cliente actual. El daemon, el worker, el harness y la
cola siguen en ejecución. En la TUI, usa `prefix+q`; ejecutar `mj` más tarde vuelve a conectarse.

**Suspender la sesión…** (`prefix+shift+x`) conserva la sesión lógica. Una
suspensión normal registra su intención,
crea o reutiliza de forma segura un archivo verificado, cierra y sella el relay en la
frontera capturada, y solo entonces elimina el destino gestionado exacto. Si un
punto de control falla, la suspensión falla sin destruir nada y se puede reintentar. Un reinicio
del controlador puede continuar una transición de cierre registrada previamente.

**Reanudar** aprovisiona un nuevo destino seleccionado, verifica y restaura el
archivo, vuelve a preparar las credenciales actuales y vuelve a conectar la sesión lógica.
Puedes seleccionar otro destino y otro perfil compatibles. El flujo de reanudación pregunta
si el trabajo en cola archivado debe iniciarse o descartarse.

**Mover** combina una interrupción verificada, un punto de control, el desmontaje del origen y la
reanudación en una sola operación propiedad del daemon. Está disponible para una sesión activa
al cambiar su destino, su perfil o ambos. La preparación comprueba la compatibilidad
antes de interrumpir el turno activo, y la confirmación reconoce explícitamente
esa interrupción.

Un traslado que mantiene el mismo destino, los mismos directorios adjuntos y la misma
asignación de recursos reemplaza solo el harness, en el mismo lugar. Se conservan el contenedor o la raíz del worker
bare, el espacio de trabajo, los archivos sin seguimiento y las cachés de compilación; el antiguo
daemon del worker y el directorio personal del perfil se eliminan dentro del entorno existente, el
nuevo perfil se prepara allí y el estado del harness se restaura desde el
punto de control. La memoria de los procesos en ejecución se sigue perdiendo, porque el proceso del harness antiguo
se detiene.

Un traslado que cambia el destino sigue reconstruyendo el entorno a partir del
punto de control. Un traslado así no conserva la memoria de los procesos en ejecución, los paquetes
instalados, las capas del contenedor ni archivos arbitrarios fuera del espacio de trabajo declarado.

Si un intercambio en el mismo lugar falla, o el daemon se reinicia mientras se ejecuta, Mjolnir
no lo reintenta en el mismo lugar: libera el entorno y deja la sesión detenida
con su punto de control verificado, para que puedas reintentar el traslado o reanudar con la
configuración anterior.

Se siguen aplicando las mismas reglas de compatibilidad de destino y perfil que usa la reanudación.

La confirmación del traslado enumera los prompts en cola y los comandos de configuración. Descartar
es la opción predeterminada y deja el destino inactivo. Si eliges Iniciar, el
daemon espera a que el destino esté listo y verificado antes de admitir en orden los
comandos conservados. Un prompt activo interrumpido nunca se vuelve a reproducir.

El tamaño de los recursos se hereda del origen salvo que quien hace la llamada lo borre
explícitamente; los directorios adjuntos permanecen fijados al espacio de trabajo. Un traslado cancelado o
fallido que conserva un punto de control se muestra con Reintentar el traslado y Reanudar con la
configuración anterior. Si la admisión en la cola ya había comenzado, la recuperación conserva el mismo
destino duradero y la misma elección de cola, y se niega a volver a reproducir en un relay
de reemplazo.

Cuando se selecciona el mismo harness, Mjolnir restaura su estado de sesión nativo incluido en la
lista de permitidos y verifica que se abrió la sesión nativa esperada. Cuando el
harness cambia, Mjolnir inicia una nueva sesión nativa y genera, a partir de la transcripción
canónica, un traspaso de tamaño limitado y sin herramientas. El trabajo en cola que
elijas conservar se vuelve a reproducir en el nuevo relay.

**Requisitos del traspaso entre harness.**

El traspaso es una inferencia directa y sin herramientas. Mjolnir selecciona un perfil configurado
con un modelo auxiliar utilizable y tiene en cuenta su cuota antes que la preferencia de proveedor.
Dentro de la misma clase de cuota, la preferencia es Codex GPT Luna, Muse Spark, Grok,
Kimi y, por último, un perfil de DeepSeek que ejecute su modelo DeepSeek Flash más reciente: un
perfil de DeepSeek sobre Codex, o un perfil de DSH cuya URL base sea el propio
`api.deepseek.com` de DeepSeek y cuya `DEEPSEEK_API_KEY` esté definida.
Un perfil de Codex de Z.ai (GLM) no es un modelo auxiliar. Las versiones de los modelos se resuelven
a partir de los catálogos activos de los proveedores. Los perfiles de Claude no son modelos auxiliares: una configuración solo con Claude
necesita otro perfil compatible antes de que pueda funcionar el traspaso entre harness.

La conversación visible y el estado declarado del repositorio sobreviven a un cambio de harness;
el estado privado del harness no se traduce al historial nativo de otro harness.
El traslado restaura el harness desde el punto de control en lugar de transferir procesos
activos, conserve o no el entorno.

**Destruir la sesión…** elimina de forma permanente el registro de la sesión, el entorno y el
archivo de recuperación, sin tomar un nuevo punto de control. Mjolnir indexa la
conversación en el índice del historial antes de eliminar el registro. La conversación
archivada sigue siendo buscable y puede servir de base para una nueva sesión mediante
`mj resume --history <id>`, pero no puede restaurar la copia de trabajo eliminada ni los archivos
de los que nunca se hizo push o que nunca se exportaron.

Un clon gestionado independiente es dueño de sus propias ramas. La suspensión verifica un
punto de control antes de eliminar el clon, y Reanudar lo vuelve a crear a partir del origen
y del trabajo de Git guardado. Destruir elimina esa copia de recuperación y puede descartar trabajo
del que no se ha hecho push. Las sesiones antiguas con árboles de trabajo vinculados conservan su rama
en el repositorio de origen; su cuadro de diálogo de destrucción también puede eliminar esa rama.

Cuando una suspensión falla, **Descartar los cambios desde el punto de control…** es más limitado:
requiere un archivo verificado existente, omite el nuevo punto de control, desmonta
el destino actual y deja la sesión reanudable desde ese archivo más antiguo.
Pregunta una segunda vez antes de ejecutarse. Cualquier trabajo posterior a ese archivo se puede perder.

Los comandos de sesión y las pantallas de confirmación se tratan en
[Ciclo de vida de las sesiones](/es/sessions/).

## Qué sobrevive a un fallo

| Fallo o acción | Qué ocurre |
| --- | --- |
| La TUI se desconecta o se cierra el navegador | El worker, el harness y la cola duradera continúan |
| `mj daemon stop` o reinicio del controlador | Los workers de destino desconectados continúan; un nuevo daemon se vuelve a conectar y se pone al día a partir de sus diarios |
| El host del controlador no está disponible | Los workers remotos pueden continuar el trabajo que ya está en cola; los destinos locales siguen dependiendo de que ese host siga activo |
| El proceso del worker muere o deja de responder | Mjolnir lo diagnostica, reinicia un worker confirmado como muerto o que no responde, y recupera el estado de relay a partir de su instantánea y su diario en el destino |
| Se pierde el destino | Reanudar puede recuperar mediante el espejo verificado más reciente del controlador |
| Interrupción de EC2 Spot | El aviso IMDSv2 activa el envío del espejo y, si está habilitado, de keep a S3; `--auto-replace` también provisiona un reemplazo y reanuda las sesiones |
| El estado del controlador pierde la pista de un destino gestionado que sigue en ejecución | `mj recover scan` puede encontrar el huérfano y `mj recover adopt` puede volver a agregarlo |

Si el historial nativo del proveedor ha desaparecido y no existe ningún punto de control de recuperación correspondiente,
Reanudar deja la sesión en `Error` y conserva la copia de trabajo y la transcripción
de Mjolnir. Reintentar `mj resume` no recrea ese historial. Rescata la
copia de trabajo en una sesión nueva como se describe en
[Falta el historial nativo, pero la copia de trabajo sobrevivió](/es/troubleshooting/#falta-el-historial-nativo-pero-la-copia-de-trabajo-sobrevivió).

Mjolnir es conservador con los reinicios en vivo: no mata un worker solo
porque falló una conexión. Distingue entre un worker muerto, un protocolo de enlace que no
responde, un worker que todavía está recuperando su diario y un proceso activo cuyo
transporte no está disponible temporalmente.

Para encontrar recursos gestionados sin seguimiento:

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
```

Si el almacén del daemon se perdió y el worker ya no conserva su diario
desde el principio, la adopción espera a un momento sin actividad y recupera el estado
operativo actual del worker en ese punto. Se omite toda la transcripción hasta ese corte
de recuperación, incluidos los eventos no confirmados que aún se puedan leer en el worker.
La transcripción recuperada muestra «Historial anterior a la recuperación no disponible.». La adopción
hace avanzar la confirmación del worker hasta el corte, de modo que esos eventos omitidos se pueden
descartar después. Se conservan la conversación nativa del agente, la configuración actual,
las preguntas pendientes y el trabajo en cola. Los workers cuyo diario todavía
llega hasta su principio restauran en su lugar la transcripción completa.

Los recursos más antiguos sin metadatos de propiedad actuales pueden requerir además
`--profile` y `--bundle`. La adopción es preferible a la destrucción cuando el
recurso puede contener trabajo que no está en un archivo de recuperación. Consulta el flujo
de recuperación en [Solución de problemas](/es/troubleshooting/).

## Las actualizaciones esperan a que el worker esté sin actividad

Al iniciarse, el daemon captura los binarios de worker disponibles. Usa esas
mismas compilaciones para las sesiones nuevas, la recuperación y las actualizaciones hasta que se reinicia; recompilar
o reemplazar archivos en el disco no cambia los workers de un daemon en ejecución. Reinicia
el daemon para adoptar las compilaciones de worker recién instaladas.

El daemon compara cada worker conectado con su compilación capturada. Un worker
obsoleto se reemplaza en el mismo lugar
solo en un momento sin actividad: sin prompt activo, turno autónomo del harness, prompt
en cola, herramienta en primer plano, shell del usuario, terminal del agente, comando en segundo plano ni
barrera de punto de control.

Reemplazar un worker también termina su puente ACP, así que una sesión que nunca llega a quedarse
sin actividad conserva su worker actual en lugar de sacrificar trabajo activo. Las actualizaciones
fallidas se reintentan con una espera progresiva acotada. La siguiente reanudación de una sesión detenida siempre
aprovisiona un destino nuevo e instala el worker capturado por el daemon.

Los protocolos de relay y los esquemas de archivo tienen versiones. Una compilación que no puede entender
con seguridad un formato almacenado informa de un error de compatibilidad explícito en lugar de
intentar una conversión parcial. Mantén el controlador actualizado antes de confiar en
un archivo de larga duración para la recuperación ante desastres.
