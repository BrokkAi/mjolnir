---
title: GitHub Watch
description: Seguir automáticamente las issues y las pull requests que crean o comentan las sesiones de Mjolnir.
sourceHash: "0c347fb4ed2b"
---

GitHub Watch es un servicio del daemon que suscribe automáticamente las sesiones de nivel superior y las de orquestador a las issues y pull requests de GitHub que crean, comentan o revisan, y entrega la actividad posterior a través del buzón duradero de la sesión. Cuando un subagente trabajador crea, comenta o revisa una issue o una pull request, la suscripción se asocia a la sesión de orquestador o de nivel superior a la que pertenece, y no al subagente trabajador. Los cursores de repositorio, las suscripciones, los cursores de análisis de herramientas y las claves de eventos se guardan en SQLite, de modo que el sondeo continúa tras los reinicios del daemon sin empezar de nuevo.

GitHub Watch no usa Jev ni ningún clasificador de relevancia local o alojado, así que funciona con independencia de `[jev] enabled`.

## Configurar GitHub Watch

La configuración está en `config.toml`, en `[github.watch]`:

```toml
[github.watch]
enabled = true
interval_seconds = 60
api_base = "https://api.github.com"
```

`enabled` vale `true` de forma predeterminada y controla GitHub Watch directamente. `interval_seconds` vale 60 segundos de forma predeterminada; el daemon impone un intervalo de entre 10 segundos y una hora. `api_base` es de forma predeterminada la URL de la API REST de GitHub y normalmente no hace falta cambiarlo. Las claves retiradas `local_inference` y `use_gpu` de configuraciones anteriores se siguen aceptando al cargar y se eliminan al guardar.

El daemon analiza las llamadas a herramientas completadas de las sesiones en busca de acciones de creación, comentario y revisión en GitHub (`gh`, `gh api`, `curl` y las herramientas MCP de GitHub), así como de scripts opacos que imprimen URL de issues y pull requests recién creadas (asociadas por la hora de creación del elemento frente a la ventana de la llamada a herramienta), incluidas las acciones dirigidas a repositorios ajenos a la copia de trabajo de la sesión. Las suscripciones permiten que varias sesiones sigan la misma issue o pull request, empezando desde la hora de creación para quien la crea y desde la hora de inicio de la herramienta para quien comenta, de modo que no se reproduce la discusión anterior a la suscripción. La actividad seguida incluye los comentarios de issues y pull requests, las revisiones y los comentarios de revisión, y los cambios del ciclo de vida de las pull requests, como fusionar, cerrar o reabrir. La entrega por el buzón es duradera y despierta a las sesiones inactivas o entrega en un hook de harness compatible en las sesiones ocupadas, en lugar de interrumpir una llamada a herramienta en curso.

Al crear la sesión, usa `mj new --no-github-events` o la opción **Sin eventos de GitHub** para dejar esa sesión fuera de la entrega de eventos de GitHub. Sus subagentes de Mjolnir heredan esta exclusión. Este ajuste es independiente de las credenciales de GitHub: una sesión excluida no pasa a ser destinataria de entregas aunque tenga un token. Consulta la [referencia de la CLI](/es/cli-reference/) y la [referencia de la API](/es/api-reference/) para las opciones de creación.

GitHub Watch resuelve las credenciales del repositorio seguido. Una [GitHub App](/es/github-app/) configurada emite un token de instalación limitado al repositorio correspondiente. Como alternativa, `[github] session_token_path` apunta a un archivo de PAT en el host controlador y tiene prioridad sobre los tokens de la App. Si no hay ninguno de los dos configurado (o cuando la App no está instalada en un repositorio externo), Mjolnir recurre a `GH_TOKEN`, `GITHUB_TOKEN` o `gh auth token` del entorno del controlador. Las credenciales de GitHub permiten al observador acceder a los repositorios; no activan ni desactivan Watch. Consulta [Configuración de la GitHub App](/es/github-app/) para el alcance y la configuración del token.

## Qué recibe el agente

Cuando una sesión crea, comenta o revisa una issue o una pull request, la actividad posterior en ese elemento se pone en cola para la sesión suscrita (y se omite para las acciones de la propia sesión, mediante los ID de eventos de comentario o revisión registrados y las ventanas de los turnos). El evento da al agente la identidad del repositorio y del elemento, el cambio o el comentario, y su autor cuando está disponible. Mjolnir proporciona el evento como contexto adicional en un hook posterior a la herramienta compatible o despierta a una sesión inactiva; no envía un prompt nuevo en mitad de una llamada a herramienta. Ejecutar `/clear` elimina las suscripciones de GitHub activas de esa sesión.

Si no aparece ningún evento, comprueba que el daemon está en ejecución, que `[github.watch].enabled` es true y que la sesión no se creó con `--no-github-events`. Confirma que el daemon puede autenticarse en el repositorio seguido. Después de activar un ajuste o cambiar las credenciales, deja que el sondeo se vuelva a ejecutar. El intervalo predeterminado es de un minuto.

Puedes examinar la conversación de la sesión y la respuesta del agente para ver si se usó el evento. El buzón es duradero, así que un evento puede estar esperando al siguiente hook compatible en lugar de haberse perdido. La autenticación de GitHub y los permisos de los repositorios se tratan en [Configuración de la GitHub App](/es/github-app/). Para un diagnóstico general, consulta [Solución de problemas](/es/troubleshooting/).

## Privacidad y flujo de datos

GitHub Watch sondea la API de GitHub configurada (`api_base`) con las credenciales de GitHub del daemon; cuando hay una [GitHub App](/es/github-app/) configurada, la búsqueda de la instalación y la emisión de tokens también contactan con `https://api.github.com`. No se envía a Jev ni a GLiDE ningún texto de elementos de GitHub ni ninguna conversación de sesión. Desactiva `[github.watch].enabled` para detener el sondeo de eventos de GitHub. Consulta [Seguridad](/es/security/) para la tabla completa de flujos de datos y [Configuración](/es/configuration/) para la referencia de la configuración.

Las sesiones pueden llamar a la herramienta `gh_subscribe` de `mj-util` para seguir una issue o una pull request existente. Pásale una URL de GitHub, `owner/repo#number` o `#number` cuando la sesión tiene un único repositorio de GitHub. Los comentarios, las revisiones y los cambios de estado de pull requests futuros llegan como notificaciones de GitHub Watch.

## Suscribirse a una búsqueda

`gh_subscribe` también acepta una `query` en lugar de un `target`: texto de búsqueda de issues de GitHub como `repo:owner/name is:issue label:bug crash`, o una URL de búsqueda copiada del navegador (`https://github.com/owner/repo/issues?q=...` o `/pulls?q=...`). La sesión recibe una notificación por cada issue o pull request creada después de suscribirse, la primera vez que Mjolnir ve que coincide. Un elemento que no coincide cuando se abre pero que poco después recibe una etiqueta que coincide se notifica en ese momento. Con `follow: true`, también se siguen los comentarios de cada elemento notificado, como con `target`.

La herramienta devuelve un id de suscripción como `ghq-1` y una lectura de la consulta en inglés sencillo. `gh_subscriptions` lista las suscripciones a consultas de la sesión, y `gh_unsubscribe` cancela una. Una suscripción a una consulta dura hasta que se cancela, hasta que la sesión se vacía con `/clear` o hasta que se elimina la sesión.

Límites:

- Una consulta abarca uno de los propios repositorios de GitHub de la sesión (los de su proyecto). Una consulta que nombra otro repositorio se rechaza con la lista de repositorios que tiene la sesión; inicia una sesión en ese repositorio para seguirlo. Igual que las suscripciones a elementos, una suscripción a una consulta no se elimina cuando cambian los repositorios de la sesión (se sigue en #1858).
- Una sesión iniciada con `--no-github-credentials` no puede suscribirse a consultas, porque el feed se lee con las credenciales propias de Mjolnir; `gh_subscribe(target)` sigue funcionando para los elementos públicos.
- Los elementos que ya existían cuando te suscribiste nunca se notifican, aunque más tarde reciban una etiqueta que coincida o se editen. Solo se notifican los elementos creados después de la suscripción. Las marcas de tiempo de GitHub tienen una precisión de un segundo, así que una issue abierta en el mismo segundo que la suscripción puede notificarse. El corte se fija cuando se guarda la suscripción: el más tardío entre la hora actual y la posición del feed del repositorio, de modo que un repositorio que el observador no ha leído desde hace un tiempo no notifica elementos que ya existían.
- La coincidencia usa el feed de issues del repositorio, que el observador ya lee con las credenciales de la sesión, así que no consume solicitudes de la API de búsqueda ni hace ninguna solicitud cuando te suscribes.
- Términos admitidos: `repo:`, `is:issue`, `is:pr`, `is:open`, `is:closed`, `type:`, `state:`, `author:`, `-author:` (`app/<name>` coincide con el nombre de usuario del bot `<name>[bot]`), `assignee:`, `-assignee:`, `no:assignee`, `label:` (repítelo para exigir todas las etiquetas, o sepáralas con comas para aceptar cualquiera), `-label:`, `no:label`, `in:title`, `in:body`, y palabras sueltas o frases entre comillas, que deben aparecer como palabras completas en el título o el cuerpo. Los demás términos de búsqueda de GitHub, `OR`, los paréntesis y la coincidencia de texto en los comentarios se rechazan con un mensaje que nombra el término.
