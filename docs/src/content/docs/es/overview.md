---
title: ¿Qué es Mjolnir?
description: Comprender el propósito de Mjolnir, sus límites, los harness de código compatibles y los destinos de ejecución.
sourceHash: "b8f349cbf67d"
---

Mjolnir (`mj`) es un gestor de sesiones para agentes de código que aprovisiona
sus entornos de ejecución y te permite continuar el trabajo entre harness,
cuentas y máquinas. Es compatible con Codex, Claude Code, Kimi Code, Grok
Build, Muse Code, OpenCode, DSH y Antigravity a través del Agent Client
Protocol (ACP), con un tablero en el terminal y una interfaz web personal.

Elige una cuenta de harness con independencia del destino donde se ejecuta.
Mjolnir aprovisiona contenedores o instancias, sincroniza las credenciales y
puede mover la sesión a otro destino o harness compatible. La reanudación con
el mismo harness restaura el estado nativo de la sesión; la reanudación con
otro harness conserva la conversación visible y el estado del repositorio, y
entrega al nuevo harness un traspaso condensado.

Mjolnir está diseñado para el punto en que «un agente en un terminal» deja de
escalar: varias cuentas, varios repositorios, varias máquinas y trabajo que
debe continuar después de cerrar la ventana del terminal.

Mjolnir 2.x es una nueva generación del producto. Es un plano de control de
sesiones, no una continuación del cliente interactivo 1.x. Los conceptos y la
configuración de una instalación 1.x no deben copiarse en una configuración de
la versión 2.

## Cómo encajan las piezas

Una instalación de Mjolnir tiene cuatro partes principales:

1. El **daemon controlador** es dueño de la base de datos local de sesiones,
   aprovisiona destinos, sincroniza las credenciales y sirve la interfaz web.
2. Un **destino** es el lugar donde se ejecuta una sesión: una copia de trabajo
   o un clon local, un contenedor o una máquina SSH con nombre, incluido un
   host EC2 persistente.
3. Un **worker de sesión** se ejecuta en ese destino junto al harness
   seleccionado. Es dueño de la cola de comandos duradera y del diario de
   eventos, por lo que no depende de que haya un cliente de terminal conectado.
4. El **tablero en el terminal** y la **interfaz web** son clientes
   del daemon. Desconectar un cliente no detiene la sesión.

Un perfil selecciona una cuenta de harness y un destino selecciona el límite de
ejecución. Las sesiones en contenedores gestionados usan un bundle (un conjunto
de repositorios con nombre) que describe los
repositorios de su espacio de trabajo; las sesiones bare, en cambio, seleccionan
un directorio de proyecto existente, que puede ser una simple carpeta local.
Consulta [Perfiles y harness](/es/profiles/), [Espacios de trabajo y
bundles](/es/workspaces-bundles/) y [Destinos](/es/targets/).

## Objetivos

Mjolnir está hecho para:

- ejecutar muchas sesiones simultáneas y mantener duraderos sus prompts, su
  salida y su trabajo en cola;
- combinar los modos sin restricciones de los agentes con destinos aislados y
  desechables;
- guardar un punto de control de una sesión en un archivo de recuperación
  verificado y reanudarla en un destino recién aprovisionado;
- mantener un único perfil de harness canónico en el controlador mientras
  sincroniza un subconjunto incluido en una lista de permitidos con las
  sesiones activas;
- mostrar las sesiones, la capacidad de los destinos, la cuota de las cuentas y
  el estado de las credenciales en un solo plano de control;
- fallar de forma visible cuando no se puede demostrar que un punto de control,
  una operación de destino o un límite entre versiones es seguro; y
- seguir siendo utilizable por las personas a través de las interfaces del
  terminal y web, y por los agentes de código a través de diagnósticos legibles
  por máquina y una CLI programable.

## No objetivos

Mjolnir, deliberadamente, no pretende ser nada de lo siguiente:

- **Un agente de código.** No planifica el trabajo, no edita código ni elige un
  modelo por ti. Eso lo hace el harness configurado.
- **Un instalador privilegiado del host.** No instala Podman ni Docker, no
  edita las asignaciones de ID subordinados, no crea redes de AWS ni hace
  accesible un host SSH. `mj doctor` comprueba los requisitos previos e indica
  las soluciones.
- **Una herramienta de clonación de máquinas.** No copia un directorio personal
  completo en un destino. Los archivos de inicio del shell, las claves SSH y
  GPG, el estado del editor, la configuración de la nube y las credenciales
  arbitrarias de paquetes quedan fuera del contrato de preparación de perfiles.
- **Un servicio multiusuario para equipos.** Un daemon por usuario es dueño del
  almacén de sesiones. La interfaz web es un control remoto personal con un
  único dominio de confianza del visor, no un sistema de autorización para un
  equipo.
- **Un planificador.** Mjolnir informa de la capacidad de los destinos, pero no
  reparte la carga ni rechaza trabajo según la utilización.
- **Un gestor de destinos in situ.** Los contenedores y las instancias
  desechables se reconstruyen a partir de archivos de recuperación. Los
  paquetes y archivos fuera del espacio de trabajo declarado no forman parte
  del estado duradero del destino.
- **Un conversor de formatos de mejor esfuerzo.** Los formatos de
  retransmisión y de recuperación no compatibles se rechazan en lugar de
  restaurarse parcialmente.

## Harness compatibles

Estas son las integraciones que incluye Mjolnir 2.x hoy:

| Harness | Valor de configuración | Credenciales | Vista de cuota | Estado nativo en los puntos de control | Aprobaciones del guardián en destinos sin aislamiento |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | Sí | Sí | Sí | Sí |
| Claude Code | `claude` | Sí | Sí | Sí | Sí |
| Kimi Code | `kimi` | Sí | Sí | Sí | Sí (guardián de Mjolnir) |
| Grok Build | `grok` | Sí | Sí | Sí | Sí |
| Muse Code | `muse` | Sí | Sí | Sí | Sí |
| Muse Code (ACP nativo) | `muse-native` | Sí | Sí | Sí | Sí (el juez de aprobaciones de Muse) |
| OpenCode | `open-code` | Sí | No | Sí | Sí (guardián de Mjolnir) |
| DSH | `dsh` | Clave de API | No (precio por uso, muestra `API`) | Sí | Sí (guardián de Mjolnir) |
| Antigravity | `antigravity` | Inicio de sesión de Google | Sí | Sí | Sí (guardián de Antigravity) |

«Estado nativo» significa que Mjolnir puede reanudar la propia sesión del
harness cuando se vuelve a seleccionar el mismo harness. Una reanudación con
otro harness, en cambio, restaura el espacio de trabajo y entrega un traspaso de
tamaño limitado derivado de la transcripción canónica. Consulta [Durabilidad y
recuperación](/es/durability/).

Antigravity usa su propio guardián y su propio revisor en los destinos sin
aislamiento. Kimi Code, OpenCode y DSH no tienen revisor propio y ejecutan
comandos en el host sin sandbox. En un destino sin aislamiento que conserva las
aprobaciones configuradas, el [guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir)
revisa cada acción por la que preguntan, con el mismo harness y el mismo
modelo. Actualmente el adaptador `muse` acepta una sola raíz de espacio de
trabajo, así que usa un bundle de un solo repositorio o un único directorio de
proyecto bare, sin directorios adjuntos; `muse-native` acepta raíces
adicionales.

## Máquinas y entornos de ejecución compatibles

Una máquina es un host: `local` (este equipo) o `ssh` (un host con nombre,
incluidos los hosts EC2 creados con `mj ec2 create`). Un entorno de ejecución
indica cómo se ejecuta la sesión en ella.

| Lo que obtienes | Entorno de ejecución | Máquina | Política de ejecución | Límite de la sesión |
| --- | --- | --- | --- | --- |
| Copia de trabajo local o clon aislado | `bare` | `local`, en un host controlador Linux o macOS | Aprobaciones configuradas | Directorio existente o clon independiente en `.mj/clones/` |
| Contenedor de Podman | `podman` | `local`, en Linux o WSL2 | Sin restricciones | Contenedor desechable |
| Contenedor de Docker | `docker` | `local`, con un daemon de Docker para Linux accesible, incluida una VM en macOS | Sin restricciones | Contenedor desechable |
| Apple container | `apple-container` | `local` o una máquina `ssh`, en macOS 26+ con Apple silicon | Sin restricciones | Contenedor desechable |
| Copia de trabajo remota o clon aislado | `bare` | una máquina `ssh`, un host Linux con nombre | Guardián o sin restricciones | Directorio existente o clon independiente en ese host |
| Podman por SSH | `podman` | una máquina `ssh` | Sin restricciones | Contenedor remoto desechable |
| Docker por SSH | `docker` | una máquina `ssh` | Sin restricciones | Contenedor remoto desechable |

«Aprobaciones configuradas» significa que el perfil del harness sigue
controlando su comportamiento de aprobación. «Sin restricciones» significa que
Mjolnir selecciona deliberadamente el modo de acceso completo del harness y
confía en el límite del entorno de ejecución para contener el radio de impacto.
Los controles exactos y los límites de los datos se documentan en
[Límites de seguridad](/es/security/).

Usa un destino bare local cuando quieras específicamente que el agente trabaje
en tu máquina con sus aprobaciones normales. Usa un contenedor para un entorno
desechable con acceso completo. Usa SSH o EC2 cuando el trabajo necesite otro
host, otra arquitectura u otro grupo de capacidad. Los requisitos de cada
entorno de ejecución se recogen en la [guía de destinos](/es/targets/).

El controlador, el visor y el worker bare local se ejecutan en Linux y macOS.
En macOS también están disponibles Apple container, Docker a través de una
VM Linux y los destinos remotos. Windows nativo no es compatible; ejecuta
Mjolnir en WSL2.

## Adónde ir a continuación

- [Instala Mjolnir](/es/install/) y sigue el [Inicio rápido](/es/quickstart/)
  para una primera sesión.
- Lee [Interfaz del terminal](/es/terminal-surface/) para conocer el tablero y
  sus teclas globales.
- Revisa [Límites de seguridad](/es/security/) antes de seleccionar un destino
  sin restricciones o remoto.
- Lee [Durabilidad y recuperación](/es/durability/) antes de confiar en una
  sesión para trabajo desatendido.
- Explora las [Notificaciones](/es/notifications/), el [Tablero de uso y la cuota](/es/usage-and-quota/), la [delegación](/es/sessions/#cómo-funcionan-los-subagentes-de-mjolnir) y [GitHub Watch](/es/github-watch/).
