---
title: Prioridad y tarjetas de decisión
description: Clasificar las tarjetas de decisión y las notificaciones en Prioridad, con Web Push y el modo ausente.
sourceHash: "ec910180715e"
---

**Prioridad → Actividad** muestra hasta 1.000 eventos en el orden en que los recibe el daemon. Los nuevos aparecen al final y desplazan los más antiguos cuando se llena la lista.

Actividad registra lo que publica el daemon. Si una solicitud se abre y se cierra mientras el daemon está desconectado del proceso de trabajo y nunca llega a verla, no aparecerá en Actividad al restablecerse la conexión.

El terminal, la aplicación de escritorio, la [interfaz web](/es/web-viewer/) y el teléfono comparten el contador. Al abrir Actividad, los eventos hasta el último que se muestra se marcan como vistos en todos los dispositivos. Las respuestas importantes siguen visibles incluso después de reiniciar. Abrir una conversación solo borra su propia marca de mensajes sin leer.

Las preguntas, las solicitudes de información, los trabajos terminados y los fallos siguen en Actividad cuando desaparecen sus controles. Al responder a una tarjeta de decisión, se añade una entrada con el título, tu elección y cualquier nota. Descartar una tarjeta también añade una entrada.

**Decisiones** agrupa por sesión las tarjetas abiertas, las solicitudes y el trabajo terminado. El signo `?` indica una solicitud explícita, incluso de un subagente. Las respuestas que parecen preguntas llevan un `!` hasta que abras Actividad. La pantalla de ausencia muestra las sesiones de Decisiones que te esperan.

Al abrir la sesión desde un aviso de trabajo terminado, se descarta solo ese aviso. El evento permanece en Actividad.

Al silenciar una sesión se retiran sus actualizaciones. Al reactivar los avisos solo aparecen las nuevas. Las consultas de revisión siguen visibles.

## Tarjetas de decisión

Los agentes de nivel superior usan `propose_decision` para presentar un titular inmutable y de una a nueve opciones etiquetadas con sus consecuencias, una recomendación con criterio propio, Markdown estructurado y tablas comparativas, y preguntas y respuestas de contexto precargadas con citas. `append_decision_context` agrega pruebas o preguntas y respuestas sin cambiar las opciones; `withdraw_decision` retira una tarjeta. Para una consulta de revisión en pausa, el agente propone una tarjeta con opciones adaptadas a los hallazgos; si la retira, la revisión sigue en pausa hasta que se responde a una tarjeta que la sustituya. Los subagentes gestionados y los orquestadores no reciben estas herramientas: consultan con su agente principal.

Elige una opción, envía una respuesta rápida en línea o descarta una tarjeta que lo permita. La respuesta entra en el buzón duradero de la sesión como entrada de confianza del usuario: llega a un agente en ejecución en su siguiente límite entre herramientas cuando hay hooks configurados, o despierta de inmediato a una sesión inactiva. Los agentes pueden seguir con trabajo independiente mientras decides. Las tarjetas de decisión funcionan con independencia del clasificador de turnos GLiDE.

En una consulta de revisión, **Preguntar (mantener la pausa)** envía tu respuesta rápida como pregunta y deja abierta la tarjeta. El agente puede añadir la respuesta a la tarjeta. En el terminal, Alt+k pregunta incluso con una opción resaltada. **Indicar y reanudar** envía instrucciones y desbloquea la revisión. Intro confirma la opción resaltada en el terminal o, si no hay ninguna, envía tu respuesta y reanuda la revisión.

## Prioridad en el terminal y en la interfaz web

Prioridad está fijada en la parte superior de la lista Sesiones del terminal. Haz clic en el contador para abrir **Actividad** y ponerlo a cero o en la vista previa de decisiones para abrir **Decisiones**. Su vista a altura completa te permite desplazar el flujo Actividad o Decisiones, responder en línea o ir a la sesión. En el terminal, `Alt+a` cambia de pestaña y `Alt+[` / `Alt+]` recorren los eventos de la pestaña actual. La navegación de la interfaz web abre **Prioridad** en `/#priority`; `/#notifications` y `/#notifications/<id>` siguen siendo alias transparentes para los marcadores y las URL de Web Push. Usa **Descartar el fallo** para quitar un fallo sin responder a una solicitud pendiente.

El recorrido de atención de `prefix+o` selecciona primero los fallos, y luego las sesiones inaccesibles, las sesiones que esperan una entrada, las actualizaciones importantes y las respuestas no leídas de todos los espacios de trabajo. **Configuración → Avanzado → Orden de las sesiones → Prioridad** es una disposición distinta de la lista de sesiones.

## Alertas del terminal

En el tablero del terminal, abre **Configuración → Notificaciones**. Estos valores se guardan en `config.toml`, en `[notify]`:

```toml
[notify]
mode = "terminal"       # "off", "terminal", or "system"
bell = true
delay_seconds = 2
title = true
```

`mode = "terminal"` es el valor predeterminado y usa el aviso sonoro del terminal. Funciona a través de SSH y de los multiplexores de terminal que dejan pasar el aviso sonoro. `mode = "system"` usa la utilidad de notificaciones del sistema operativo local: `osascript` en macOS, `notify-send` en Linux o una notificación emergente de PowerShell en Windows. `mode = "off"` desactiva estas alertas del cliente de terminal. `bell` controla el aviso sonoro de forma independiente, incluido si acompaña a una notificación del sistema. `delay_seconds` es el número de segundos que una sesión debe seguir necesitando atención antes de que se emita una alerta; el retraso predeterminado filtra las solicitudes que el propio agente responde. `title` controla de forma independiente los recuentos de sesiones en espera y no leídas del título de la ventana del terminal, incluso cuando `mode` está en off.

Estas alertas pertenecen al cliente de terminal conectado. No cambian [Prioridad](#prioridad-en-el-terminal-y-en-la-interfaz-web), la atención del daemon ni las suscripciones push del navegador.

## Ausentarse

Elige **Ausentarse** en la paleta de comandos (o **Ausentarse** en Prioridad de la interfaz web, o en la barra de título de la [aplicación de escritorio](/es/desktop/#ausentarse)) para poner en ausente la presencia del operador, que gestiona el daemon. La presencia se guarda en la base de datos del daemon, así que cerrar la ventana del terminal o la pestaña del navegador no la borra. Mientras estás ausente, a un agente que hace una pregunta o necesita permiso se le pide que, si es posible, siga con trabajo útil. Si repite la misma solicitud, esta te espera y aparece en la pantalla de ausencia. Cuando vuelvas, regresa desde la pantalla de ausencia, desactiva el modo ausente en Prioridad de la interfaz web o ejecuta `mj daemon afk off`.

Puedes establecer **Configuración → Avanzado → Ausente automáticamente tras (minutos)**, o `advanced.auto_afk_minutes` en `config.toml`. Su valor predeterminado es `0`, que desactiva la ausencia automática. Un valor positivo activa el modo ausente tras ese número de minutos sin actividad registrada del operador. El tablero del terminal, la interfaz web y la aplicación de escritorio informan de la actividad mientras están abiertos: cualquier pulsación de tecla, clic, pegado o escritura en ellos reinicia el temporizador. Para cambiar la presencia del daemon desde un script, usa `mj daemon afk on`, `mj daemon afk off` o `mj daemon afk status`.

Las tarjetas de decisión abiertas siguen abiertas en el modo ausente. Los agentes principales reciben los avisos de confianza `OperatorAway` y `OperatorBack` y pueden usar un valor predeterminado reversible cuando proceda. El modo ausente no silencia las notificaciones. Las solicitudes que te esperan siguen apareciendo en las vistas Prioridad del terminal y de la web. Mientras estás ausente, el worker responde a la primera pregunta o solicitud de permiso de ACP de cada tipo y pide al agente que continúe, incluso cuando Jev está desactivado. Se consulta a Jev en las preguntas posteriores para saber si una pregunta nueva difiere de otra ya respondida; con Jev desactivado, las solicitudes posteriores te esperan.

## Web Push

Web Push envía una notificación al navegador o al dispositivo cuando una sesión necesita atención, incluso cuando la interfaz web no está abierta. Actívalo desde el banner de push en **Prioridad** o en **Configuración → Notificaciones**. Cada perfil de navegador y cada dispositivo tiene su propia suscripción. En Configuración, puedes desactivar la suscripción del dispositivo actual o enviarle una notificación de prueba. El estado indica si este navegador tiene permiso, una suscripción activa y una ruta de entrega que funciona. Descartar el banner solo oculta la oferta; no suscribe ni desactiva push.

Web Push requiere un contexto de navegador seguro, las API Notifications y Push del navegador y un service worker activo. Usa HTTPS; el navegador puede considerar seguro el HTTP sin cifrar en loopback solo en ese mismo dispositivo, así que no hará segura la conexión de un teléfono remoto. Un certificado HTTPS de Tailscale o un certificado TLS configurado explícitamente proporciona HTTPS a los dispositivos remotos. En iOS, abre el sitio en Safari, usa **Añadir a pantalla de inicio** y activa las notificaciones desde la aplicación web instalada.

Una notificación push abre la sesión correspondiente en la interfaz web. Si la interfaz web ya está abierta, el clic la enfoca y navega dentro de la aplicación, de modo que se conserva un borrador sin enviar.

## Silenciamiento, privacidad y solución de problemas

`[notify]` controla las alertas del cliente de terminal. No activa ni desactiva Web Push. La activación de Web Push y el permiso del navegador son por dispositivo. `mj new --ignore-notifications` (también disponible como **Iniciar con las notificaciones ignoradas** al crear una sesión) suprime las notificaciones de esa sesión; no suspende la sesión ni le impide pedir una entrada.

El daemon crea y guarda su clave privada de firma VAPID en su directorio de datos local. Guarda el endpoint de Web Push y las claves de cifrado de cada navegador en su base de datos local para poder entregar mensajes push cifrados. La carga útil cifrada contiene un título, un cuerpo de mensaje breve, un enlace a la sesión en la interfaz web e identificadores que sirven para actualizar la notificación correspondiente. El servicio push del navegador ve el endpoint de destino y los metadatos de entrega; la carga útil de Web Push está cifrada para la suscripción del navegador. Trata la base de datos del daemon y la suscripción del navegador como información sensible. Los límites de confianza y los flujos de datos completos se describen en [Seguridad](/es/security/).

Si las alertas no llegan:

- Para el aviso sonoro del terminal o la alerta de escritorio, revisa **Configuración → Notificaciones**, los permisos de notificación del terminal o del sistema operativo y si el multiplexor de terminal o el terminal remoto deja pasar los eventos de aviso sonoro. `mode = "system"` también requiere que la utilidad de la plataforma esté disponible.
- Para push, abre **Configuración → Notificaciones → Notificaciones push** y revisa el estado. Usa **Enviar una prueba** para distinguir un problema de entrega de una alerta de sesión que falta. Si el permiso del navegador está denegado, permite primero las notificaciones en la configuración del sitio de ese navegador.
- Confirma que la página se carga por HTTPS en los dispositivos remotos. Una dirección local `http://127.0.0.1` solo la puede usar un navegador en el controlador; no proporciona acceso remoto seguro. Consulta [Acceso a la interfaz web](/es/web-viewer/) para configurar HTTPS y Tailscale.
- En iOS, usa la aplicación web de la pantalla de inicio. Una pestaña normal de Safari no proporciona la compatibilidad con push necesaria.
- Revisa el estado de Jev si una solicitud ambigua solo de texto no se clasificó como que requiere atención. Los formularios explícitos y los fallos registrados no dependen de Jev. Consulta [Sesiones](/es/sessions/) y [Solución de problemas](/es/troubleshooting/).

Para el esquema de configuración completo, consulta [Configuración](/es/configuration/); para saber cómo se protege el acceso desde el navegador, consulta [Interfaz web](/es/web-viewer/).
