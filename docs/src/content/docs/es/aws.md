---
title: "Máquinas AWS EC2"
description: "Crear, listar y destruir hosts Podman persistentes de EC2 para las sesiones de Mjolnir con mj ec2."
sourceHash: "9a84b45d849e"
---

Mjolnir aprovisiona hosts EC2 persistentes con Podman. Las sesiones comparten el
host y la caché de compilación; cerrar una sesión elimina su contenedor. El host
permanece hasta que `mj ec2 destroy` lo termina.

## Hosts de Podman persistentes

Mjolnir usa AWS SDK for Go v2 para hacer solicitudes directamente a AWS y
resuelve las credenciales mediante la cadena estándar de credenciales de AWS.
Necesitas OpenSSH para administrar el host. Instalar AWS CLI es opcional.

El SDK no usa las credenciales `AssumeRole` almacenadas en caché por AWS CLI ni
solicita MFA mediante `mfa_serial`. Para operaciones desatendidas, usa un perfil
de IAM Identity Center (SSO) con una sesión iniciada o configura
`credential_process` con un proveedor no interactivo que pueda renovar las
credenciales.

Los hosts EC2 y las instantáneas existentes reutilizan el nombre de perfil de
AWS guardado. Al cambiar de proveedor, conserva ese nombre de perfil, la cuenta
de AWS, el rol y la región, y asegúrate de que el proveedor proporcione la
identidad final sin solicitar MFA mediante `mfa_serial`.

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8
mj ec2 list
mj new --workspace work --profile codex --target builder --bundle project
mj ec2 destroy builder
```

Las opciones obligatorias `--cpus` y `--memory-gib` establecen el tamaño predeterminado de cada contenedor de sesión.

`create` lanza la imagen oficial actual de Ubuntu 24.04 para la arquitectura de
CPU de la instancia, instala Podman sin root y espera a las comprobaciones de
estado de EC2 y a cloud-init. Agrega la máquina SSH y el destino Podman a tu
configuración activa y luego precarga la imagen de desarrollo de mj mediante el
mismo proceso de refresco de imágenes que usa el daemon.
Una sesión lanzada mientras esa precarga está en curso espera en la barrera
compartida de imágenes de mj en lugar de iniciar otra descarga. Si la precarga
falla, la creación mantiene el host registrado e imprime una advertencia; el
daemon puede reintentar la descarga.
Las sesiones SSH sin aislamiento están desactivadas para este host; SSH se sigue usando para gestionar Podman.
La VM sigue en ejecución aunque las sesiones se suspendan o se destruyan. Sus
cargos bajo demanda de cómputo, almacenamiento y red continúan hasta que la
detengas o la destruyas.

Agrega `--spot` para solicitar un host Spot de una sola vez. Opcionalmente, pasa
`--spot-max-price <USD/h>`; sin ella, el precio On-Demand es el límite.
Los rechazos por falta de capacidad avanzan por las preferencias de tipo y zona
solicitadas. Un precio máximo inferior al precio Spot, en cambio, detiene la
búsqueda, porque AWS mantiene abierta esa solicitud y aún puede atenderla;
ejecuta `mj ec2 destroy` sobre la operación para cancelarla. Los hosts Spot no
se pueden detener ni iniciar. AWS puede recuperarlos con un aviso de
aproximadamente dos minutos, sin garantía. Un vigilante IMDSv2 del daemon en cada host Spot Podman activo envía el espejo del punto de control en vivo y, si está habilitado, `.mj/keep` a S3. Agrega `--auto-replace` junto con `--spot` para provisionar un reemplazo y reanudar automáticamente las sesiones interrumpidas. `mj ec2 destroy` también cancela una
solicitud Spot pendiente. Etiquetar la solicitud requiere los permisos
RunInstances y CreateTags de EC2 para el recurso `spot-instances-request`.

Las sesiones en ejecución publican puntos de control incrementales en vivo en el almacén local `session-mirrors/` del daemon al conectar el worker, terminar un turno, cambiar una referencia o commit de Git, recibir un aviso de interrupción de EC2 Spot y suspender explícitamente. El trabajo posterior al último espejo publicado todavía puede perderse si desaparece el destino.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contiene archivos temporales grandes, evidencias y recibos. Está excluido de Git y de los espejos de puntos de control del daemon. Mover a otra máquina lo transfiere directamente; Suspender lo descarta después de la confirmación para descartar keep.

En destinos EC2 Spot, `.mj/keep` se sincroniza con S3 de forma predeterminada; en otros destinos EC2, actívala con `keep_s3 = true` (la opción de configuración del destino EC2; Automático la activa en Spot) o `mj ec2 create --keep-s3`. El bucket predeterminado, `mj-keep-<account-id>-<region>`, se crea cuando se necesita, con acceso público bloqueado, cifrado predeterminado AES-256, versionado desactivado y una regla que cancela las cargas multiparte incompletas tras un día. Cámbialo con `keep_bucket = "s3://bucket[/prefix]"` o `--keep-bucket s3://bucket[/prefix]`; usa `keep_bucket = "off"` o `--keep-bucket off` para desactivar la sincronización, incluso en Spot.

El daemon firma previamente URL de corta duración con sus credenciales de AWS y las envía por el relay SSH; no se requiere un rol de IAM para la instancia. El worker carga los archivos modificados directamente a S3 al conectar el worker, terminar un turno, cambiar una referencia o commit de Git y recibir un aviso de interrupción Spot, con cargas multiparte por encima de 16 MiB; el daemon completa esas cargas y elimina las claves borradas. Tras la pérdida del host EC2, el reemplazo automático o `mj resume` en cualquier destino descarga los archivos guardados y verifica su SHA-256 antes de iniciar el worker. Si falla la descarga o la verificación, Reanudar se interrumpe antes de iniciar el worker, impidiendo que un directorio vacío sobrescriba S3. La barrera por pérdida de Spot conserva el prefijo; Suspender o Destruir intencionalmente, o Mover a un destino sin la misma configuración de keep en S3, elimina el prefijo de la sesión y las cargas multiparte incompletas.

La creación también eleva los límites del kernel del host para muchos
contenedores a la vez (`/etc/sysctl.d/90-mj-limits.conf`: instancias y
vigilancias de inotify, cuota del keyring); `mj ec2 tune <name>` vuelve a
aplicar ese archivo a un host existente.

El tipo de instancia es obligatorio. `--zone` es obligatoria y proporciona la
región; `--region` puede sustituir la región deducida. `--aws-profile`
selecciona las credenciales de AWS, con independencia de los perfiles de harness
de mj. La subred predeterminada debe tener una puerta de enlace de internet; usa
`--subnet` para otra subred pública de esa zona. El comando crea una Elastic IP
etiquetada (estable entre detenciones e inicios), una clave SSH dedicada y un
grupo de seguridad que permite SSH solo desde la IPv4 pública detectada del
controlador, o desde el `--ssh-cidr` explícito. Exige IMDSv2 y conecta un disco
raíz del sistema operativo gp3 cifrado de 16 GiB y un disco de datos gp3 cifrado
de 200 GiB formateado como XFS (`reflink=1`, montado en `/mnt/ebs`).
`--disk-gib` establece el tamaño del disco de datos, `--disk-mbps` su
rendimiento en MiB/s y `--disk-iops` sus IOPS aprovisionadas.
Las opciones de rendimiento omitidas usan los valores predeterminados de gp3 de
AWS (125 MiB/s y 3000 IOPS). AWS valida la combinación de tamaño y rendimiento
solicitada frente a sus
[límites de gp3](https://docs.aws.amazon.com/ebs/latest/userguide/general-purpose.html).
Por ejemplo:

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8 \
  --disk-gib 512 --disk-mbps 500 --disk-iops 12000
```

`/tmp` y `/home/ubuntu` se montan con bind sobre `/mnt/ebs` por el UUID del
sistema de archivos, lo que mantiene las cachés de repositorios, las subidas
preparadas y los archivos temporales fuera del disco del sistema operativo.
Cada host de Podman recibe el `mbx` fijado de mj sin selección de enlazador,
porque los contenedores leen tal cual la configuración de mbx del host (consulta
[Caché de compilación](/es/containers/#caché-de-compilación-mbx)). Sin SSD NVMe locales, Podman usa OverlayFS nativo sin root en
`/home/ubuntu/.local/share/containers/storage` y `mbx` usa `/mnt/ebs/mbx` en
el volumen EBS XFS.

Las instancias con SSD NVMe locales, como C8id o M8id, usan automáticamente esos
SSD para un pool ZFS en bandas. Solo los dispositivos identificados como
almacenamiento de instancia de EC2 entran en el pool; EBS sigue siendo el disco
del sistema operativo y del directorio personal. `--zfs-cache`, además, rechaza
un tipo de instancia sin almacenamiento NVMe local adecuado.

El pool se monta en `/mnt/nvme` con compresión lz4, registros de 128 KiB,
`xattr=sa` y tiempos de acceso relativos. Las capas escribibles y los volúmenes
con nombre de Podman están en `/mnt/nvme/podman`, con OverlayFS sin root a
través de `fuse-overlayfs`. Cada contenedor de mj tiene su propio volumen de
Podman montado en `/tmp`, de modo que tanto su capa de espacio de trabajo como
sus archivos temporales usan NVMe. En los hosts con NVMe local, `mbx` está en
`/mnt/nvme/mbx`.

El contenido de los SSD locales sobrevive a un reinicio, pero se pierde al
detener e iniciar, hibernar o terminar la instancia, incluidos todos los
espacios de trabajo de los contenedores y los volúmenes `/tmp`. Suspende las
sesiones en puntos de control verificados antes de detener el host cuando su
trabajo deba sobrevivir. Un servicio de arranque importa el pool existente o
recrea un almacenamiento vacío tras la pérdida del almacenamiento de instancia.
Los servicios de usuario sin root lo esperan; los discos con firmas ajenas nunca
se formatean.

`list` muestra los hosts etiquetados y las creaciones locales sin terminar. Sin
`--region`, consulta las regiones de tus registros de aprovisionamiento
guardados para el perfil de AWS seleccionado, o usa la región predeterminada
configurada para el SDK cuando no hay registros. Pasa `--region` para descubrir
hosts creados desde otro controlador. Agrega `--json` para obtener una salida
legible por máquina en `create` y `list`.

Cada creación imprime un ID de operación y un comando de limpieza antes de
asignar recursos en la nube. Si falla el arranque inicial, el registro del
destino o una solicitud a la nube, los recursos propios y la clave SSH quedan
disponibles para su inspección. Usa `list` y luego `destroy <operation-id>`
para limpiar antes de reintentar. Una respuesta de inicio perdida se puede
recuperar a través de las etiquetas de AWS de la misma operación; no reintentes
manualmente un inicio incierto con un token de cliente nuevo. Un
inicio incierto permanece en `list` con su token de cliente y las búsquedas
de descubrimiento. Cada reintento de `destroy` vuelve a buscar por el token de
cliente de la instancia y por las etiquetas de la operación (y por las etiquetas
de la solicitud Spot en un inicio Spot). Si AWS sigue sin devolver ninguna
instancia, se conservan el registro y las claves. El inventario de instancias de
EC2 tiene consistencia eventual, así que `destroy` también conserva el registro
cuando no puede ver un ID de instancia que `RunInstances` confirmó; reintenta
cuando AWS se ponga al día. Una vez confirmada la terminación, el registro
guarda ese hecho para que un reintento pueda terminar una limpieza parcial
después de que EC2 deje de listar la VM terminada. Después de comprobar tú mismo
la consola de AWS, `mj ec2 destroy <operation-id>
--forget-uncertain` elimina solo el registro local de la operación y sus claves;
no elimina recursos de AWS ni quita configuración. También acepta un registro
cuya instancia confirmada no apareció en la lista de EC2. En ese caso, primero
vuelve a comprobar la cuenta, la región y el ID de instancia registrados, y se
niega mientras EC2 liste la instancia, pero un inventario que sigue con retraso
no puede demostrar que una instancia ya no existe: usa esta opción solo después
de confirmar en la consola de AWS que no hay ninguna instancia en ejecución.

`destroy` acepta un nombre de destino, un ID de instancia o un ID de operación.
Termina de forma permanente la VM gestionada seleccionada, incluidas todas las
sesiones y sus discos EBS, y después libera su Elastic IP etiquetada y elimina
solo su grupo de seguridad y su par de claves etiquetados, la configuración de
mj correspondiente y los archivos de claves locales. Conserva las credenciales y
la configuración hasta que la terminación en la nube tiene éxito, y se puede
repetir después de una limpieza parcial. No termina VM que no tengan la
etiqueta de propiedad `mj:managed-by=mj-ec2`. Los registros de sesión de un
host destruido conservan su transcripción, pero ya no pueden llegar a ese host;
suspende o destruye primero las sesiones cuando quieras conservar sus datos de
recuperación o la limpieza normal de las sesiones.

Los permisos de AWS incluyen el descubrimiento de instancias, imágenes, subredes
y tipos de EC2; la creación y eliminación de pares de claves y grupos de
seguridad etiquetados; la autorización de entrada; el inicio; las
comprobaciones de estado; la terminación; la asignación, asociación y liberación
de Elastic IP; y `GetParameter` de SSM para la imagen pública de Ubuntu.
No se crea ningún rol de IAM ni ninguna VPC.
