---
title: Revisión de código
description: Configurar los revisores y revisar el trabajo con commit antes del push.
sourceHash: "37148dfb2846"
---

Mjolnir revisa el trabajo con commit antes del push siempre que haya revisores configurados. Un revisor se ejecuta como una sesión hija oculta y usa el modelo y el esfuerzo seleccionados para su puesto de revisor. Abre **Revisores** en el borde inferior del prompt para leer su conversación.

## Configurar los revisores

**Configuración → Revisión de código** selecciona hasta tres filas de revisores. Cada fila tiene un modelo y un esfuerzo. **Configurar automáticamente** rellena las filas con los modelos que ofrecen los perfiles activados. En el momento de la revisión, Mjolnir elige un perfil activado que ofrezca el modelo y el esfuerzo de cada fila.

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "xhigh"
```

Una lista vacía significa que no hay revisores configurados. Pulsa **Configurar automáticamente** en Configuración → Revisión de código para elegir revisores. Elige la primera combinación disponible: Terra, Sol y Haiku; Terra y Sol; tres Haiku; dos DeepSeek Flash; Grok; o Kimi K3.1 o posterior. Usa el modelo anunciado más reciente dentro de cada familia. Si no hay ninguna combinación disponible, elige los revisores en **Configuración → Revisión de código**. Una elección de `--reviewer` a nivel de sesión activa la revisión, salvo que esa sesión use `--review off`.

Las antiguas claves de configuración `count`, `profile`, `model`, `effort`, `tier`, `trigger` y `enabled` se siguen pudiendo leer; `trigger` y `enabled` se descartan al guardar la configuración. Una configuración existente sin `[review]`, o una tabla `[review]` sin `reviewers` ni `model`, conserva la antigua selección Auto. El daemon guarda las filas de revisores después de que el descubrimiento de capacidades tenga éxito; si el descubrimiento falla, lo reintenta. Los demás guardados de la configuración conservan esta selección pendiente. Una configuración nueva empieza sin revisores. Un `reviewers = []` explícito se queda vacío.

### Resumen de relaciones

Un redactor de resúmenes es un paso adicional opcional antes de que empiecen los revisores. Está desactivado salvo que lo actives en `config.toml`:

```toml
[review]
brief_writer = { enabled = true, model = "gpt-6.1-sol", effort = "high" }
```

Con el redactor activado, una sesión de redacción oculta lee el cambio y el resto del repositorio, y luego devuelve una lista breve de relaciones entre el código modificado y su entorno: quién lo llama, qué más lee o escribe el mismo estado y qué otras rutas llegan a él. Cada elemento lleva anclas `file:line`. El prompt de cada revisor incluye entonces la lista bajo «Relations computed from the repository», etiquetada como relaciones y no como hallazgos. `model` es obligatorio mientras el redactor está activado, y se resuelve a un perfil activado igual que el modelo de un revisor.

El redactor nunca bloquea una revisión. Si no puede iniciarse, termina sin devolver nada o se cancela con la revisión, los revisores empiezan sin resumen y el solicitante ve un aviso que lo indica. El uso del redactor se contabiliza en la sesión solicitante igual que el de un revisor, y la sesión se cierra cuando el redactor termina. La propia elección de `--reviewer` de una sesión no cambia el redactor.

El redactor está desactivado de forma predeterminada porque su efecto depende del código base. En errores del propio Mjolnir cuya causa está fuera del código modificado, un redactor GPT-6.1 Sol/high elevó la tasa de detección de los revisores GPT-6.1 Terra/high de alrededor del 20 % a alrededor del 56 %. En otro código base grande de Rust redujo esa tasa, del 17,6 % al 7,8 %, porque sus resúmenes solían pasar por alto la relación que importaba. Con los cambios ordinarios de ese código base, no redujo los hallazgos que confirmaron los revisores. Un resumen escrito por Terra aportó mucha menos mejora que uno escrito por Sol, así que usa un modelo de clase Sol para el redactor. Un resumen Sol/high cuesta alrededor de $0,20 a precios de API y añade el tiempo de ejecución del redactor antes de que empiecen los revisores. Las mediciones están en las notas de evaluación de revisiones del repositorio.

### Configuración por sesión

`mj new` y `mj import <harness>` aceptan `--review off|push` y la opción repetible `--reviewer MODEL[:EFFORT]` (hasta tres veces). `--review off` desactiva la revisión para esa sesión. `--review push` la activa. `--review turn` se rechaza. Una elección de revisores a nivel de sesión sustituye la lista global de revisores. En la API, `review.mode` acepta `off` o `push`; `turn` se rechaza.

La revisión requiere una copia de trabajo de Git con commit. Los cambios con seguimiento deben tener commit antes de la revisión; los archivos sin seguimiento se ignoran.

## Pausas para consultar el diseño

Mjolnir pausa las revisiones de un árbol de trabajo tras tres revisiones completas consecutivas con hallazgos y cada dos más después de cada consulta (rondas 3, 5, 7… en una cadena nueva). Las revisiones fallidas o incompletas no cuentan. El agente congela las ediciones, examina los hallazgos recurrentes y propone una tarjeta de decisión de consulta de revisión con opciones concretas, sus ventajas e inconvenientes, pruebas y una recomendación. Puede continuar con trabajo independiente mientras decides. Tu respuesta desbloquea esa raíz y esa ronda y llega al agente a través del buzón duradero. Si las opciones cambian, el agente puede retirar la tarjeta y proponer otra; el bloqueo sigue en pausa. Las sesiones de nivel superior se desbloquean mediante la tarjeta de consulta. Los subagentes con `handback` consultan con su sesión principal; los demás subagentes esperan una respuesta directa del usuario.

En una consulta de revisión, **Preguntar (mantener la pausa)** envía tu respuesta rápida como pregunta y deja abierta la tarjeta. El agente puede añadir la respuesta a la tarjeta. En el terminal, Alt+k pregunta incluso con una opción resaltada. **Indicar y reanudar** envía instrucciones y desbloquea la revisión. Intro confirma la opción resaltada en el terminal o, si no hay ninguna, envía tu respuesta y reanuda la revisión.

## Solicitar una revisión

Las sesiones de Claude Code, Codex, DSH, Kimi Code y Antigravity reciben la herramienta `request_review` del servidor MCP independiente `mj-review`. Cuando la revisión está activada para una sesión principal, estos harness también reciben el bloqueo de push. El agente hace commit de su trabajo y llama a la herramienta antes de hacer push. Sin argumentos, revisa el repositorio que contiene el directorio de trabajo de la sesión. `request_review(paths)` revisa juntos los árboles de trabajo indicados en una sola revisión, por ejemplo un cambio que abarca dos repositorios. Una sesión puede tener varias revisiones abiertas a la vez cuando cubren árboles de trabajo distintos: pedir la revisión del árbol de trabajo `c` mientras el árbol de trabajo `a` está en revisión inicia una segunda revisión, y cada una entrega su propio veredicto. Una solicitud que nombra un árbol de trabajo que ya cubre una revisión abierta se rechaza, y el rechazo indica que se soliciten ahora los árboles de trabajo libres o que se espere a ese veredicto. Una sesión cuyo worker es anterior a la revisión concurrente mantiene una sola revisión abierta a la vez. `/review` en Prompt, `mj review start` y `POST /review` también inician una revisión antes del push del trabajo con commit. El veredicto llega como un mensaje al agente. Si una revisión no puede iniciarse, el solicitante ve el motivo. `mj review status` muestra la revisión abierta y el veredicto.

Con `/review`, `mj review start` y `POST /review`, la revisión siempre usa la rama predeterminada. En una rama de funcionalidad apilada sobre una rama publicada en el mismo remoto, `request_review` usa de forma predeterminada `base: "auto"` y revisa los commits que hay por encima de ese requisito previo. Usa `base: "default"` para revisar respecto a la rama predeterminada antes de hacer push de una rama apilada directamente a ella. La detección de la base apilada y las exenciones por fusiones remotas en ramas de funcionalidad requieren `refs/remotes/<remote>/HEAD`; si no existe, ejecuta `git remote set-head <remote> --auto`.

Los revisores leen el cambio completo desde su base de revisión. No reciben los hallazgos anteriores en una pasada correctiva. Un veredicto con hallazgos indica al agente que los resuelva y vuelva a solicitar la revisión.

La revisión empieza desde el último commit revisado sin hallazgos cuando ese commit está en el historial actual y no es anterior a la base de comparación seleccionada. En caso contrario, empieza desde esa base, que normalmente es la base de fusión con la rama predeterminada o el requisito previo publicado de una rama apilada. Si el agente fusiona en el trabajo revisado commits más recientes de la rama predeterminada o del requisito previo publicado, la revisión cubre solo las resoluciones de conflictos y las ediciones posteriores.

Una revisión limpia hace avanzar la base de revisión. Registra el árbol revisado en `refs/mj/reviewed/<tree>`, o en `refs/mj/reviewed-stacked/<remote>/<tree>` en una revisión apilada. Una revisión apilada permite hacer push a una rama de funcionalidad, pero no autoriza un push directo a la rama predeterminada. La ref acompaña al repositorio a través de los puntos de control de Mjolnir.

## Anulaciones y base de revisión

La herramienta `override_review` recibe pares de hallazgo y motivo para los hallazgos que el agente no va a corregir. Con más de un veredicto pendiente, `path` nombra un árbol de trabajo que cubre el veredicto; con uno solo pendiente, se puede omitir. El agente debe registrarlos antes de hacer commit de otras correcciones. La anulación permite hacer push de los commits revisados exactos, pero no mueve la base de revisión. Mjolnir registra los árboles anulados en `refs/mj/overridden/<tree>`, o en `refs/mj/overridden-stacked/<remote>/<tree>` en una revisión apilada, e indica a los revisores posteriores que no vuelvan a informar de los hallazgos rechazados. Una revisión limpia o la integración en la rama predeterminada remota vacía la lista de rechazados.

Registra todos los hallazgos rechazados en una sola llamada. Puedes editar archivos rastreados y prepararlos para el commit. La anulación comprueba el árbol del commit HEAD. Si un commit cambia el árbol, se requiere otra revisión. Los workers antiguos pueden exigir un árbol de trabajo limpio hasta que se actualicen.

`set_baseline(commit, path?)` mueve la base de revisión hasta un commit cuyo árbol se revisó o se anuló. Las revisiones posteriores empiezan después de ese commit. Esto reinicia el contador de rondas y conserva los hallazgos rechazados. Las herramientas `request_review`, `override_review` y `set_baseline` las proporciona `mj-review`.

El hook pre-push acepta los árboles registrados en `refs/mj/reviewed/` o `refs/mj/overridden/`. En las ramas de funcionalidad también acepta las refs apiladas correspondientes y un commit ya publicado del mismo remoto, cuando el push conserva el historial de la rama de destino. También permite sin revisión los cambios que son solo de documentación: archivos `.md`, `.markdown`, `.rst`, `.adoc` y `.asciidoc` en `docs/`, `doc/` o `.agents/plans/`, incluidos los directorios de documentación anidados. También cumplen los requisitos los archivos en esos formatos cuyo nombre empieza por los prefijos convencionales `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG`, `NEWS`, `CONTRIBUTING`, `CODE_OF_CONDUCT` o `SECURITY`, así como los archivos sin extensión `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG` y `NEWS` de la raíz. El Markdown de otras ubicaciones sigue sujeto al bloqueo, porque las aplicaciones pueden incrustarlo como prompts o políticas en tiempo de ejecución. Los ejecutables, los enlaces simbólicos, los archivos binarios, los scripts, la configuración, los archivos de bloqueo y MDX siguen requiriendo revisión. Los archivos de instrucciones de agentes conocidos, como `AGENTS.md`, `CLAUDE.md`, `GEMINI.md` y `SKILL.md`, los archivos Markdown de prompts e instrucciones, el Markdown situado directamente en `.agents` (incluido `PLANS.md`) y los archivos de `.agents/skills`, `.github`, `.claude`, `.codex`, `.gemini`, `.cursor` y `.opencode` siguen sujetos a revisión.

La exención de documentación compara todo el árbol del push con el commit anterior de la rama de destino o con un ancestro revisado que incluya el historial de la rama de destino. En una rama nueva, un ancestro publicado en el mismo remoto y registrado localmente también puede servir como punto de comparación cuando la URL de fetch coincide con el destino del push. El hook usa ese historial local sin otra solicitud de red. Un commit de documentación encima de código sin revisar no cumple los requisitos. Un repositorio nuevo que solo contiene documentación también los cumple. Los hooks pre-push existentes del usuario se siguen ejecutando en los push exentos, y las exenciones no marcan los árboles como revisados. Una fusión de la rama predeterminada no requiere revisar los cambios ya cubiertos por la base de revisión anterior.

El hook también permite hacer push de una fusión ordinaria de dos padres entre trabajo revisado o anulado y el historial de upstream, cuando Git puede reproducir todo el árbol fusionado sin conflictos. El primer padre debe descender de un commit registrado en una ref aplicable de revisión o de anulación que el segundo padre no contenga, y debe quedar exactamente uno de esos puntos después de descartar aquellos a los que conduce otro. El segundo padre debe ser la punta actual de la rama de destino, historial de una rama publicada en el mismo remoto cuando se hace push de una rama de funcionalidad, o historial de la rama predeterminada del remoto (`refs/remotes/<remote>/HEAD`, `main` o `master`) desde una URL de fetch que coincida con la URL de push. Una actualización también debe conservar el historial existente de la rama de destino. Una resolución de conflictos, una edición adicional, un cambio de modo, un cambio sin revisar entre ese punto y la fusión, una fusión octopus o dos puntos independientes revisados o anulados siguen requiriendo revisión. `set_baseline` no es necesario antes de una fusión sin conflictos sobre un commit anulado. El commit de fusión en sí no se marca como revisado ni como anulado, así que las fusiones posteriores de upstream siguen empezando desde ese punto.

## Seguir una revisión

La conversación principal y su prompt siguen disponibles mientras trabajan los revisores. Aparece un estado breve encima del prompt. Abre **Revisores** para inspeccionar las sesiones de los revisores en el espacio de trabajo virtual; cierra el espacio de trabajo o pulsa Escape en la lista Sesiones para volver. La interfaz web funciona igual: **Revisores · n**, con el número de revisores que siguen abiertos, aparece junto a **Subagentes · n** en cuanto una sesión tiene algún revisor, y abre la misma lista filtrada a los revisores. **Subagentes** lista solo los demás hijos.

Una revisión limpia hace avanzar automáticamente el límite revisado. Los hallazgos llegan como un mensaje al agente principal, y una revisión fallida informa de su motivo. `mj review status` muestra el estado actual y el veredicto. `mj review show` lee una revisión terminada después de que se cierre, incluidos el modelo, el esfuerzo, el perfil, el informe de devolución completo, el veredicto y el uso de cada revisor. Las sesiones de los revisores se destruyen cuando termina su función; la salida de la revisión no depende de ellas y se puede seguir leyendo con `mj review show --session <id> [--review <id>]` y `GET /sessions/{id}/reviews`.

## Comportamiento en el ciclo de vida

Las nuevas sesiones principales que cumplen los requisitos capturan una base de revisión incluso cuando la revisión automática está desactivada. Una sesión cumple los requisitos cuando un perfil activado puede atender las elecciones de revisión. Una sesión iniciada sin base de revisión debe reanudarse o reiniciarse después de configurar un revisor que cumpla los requisitos. Las sesiones hijas no capturan bases de revisión independientes.

Suspender una sesión mientras hay una revisión abierta conserva su resultado como referencia. El worker del revisor no puede continuar después de que se destruya el destino. Una revisión posterior inicia una nueva sesión hija de revisor.

Mientras una revisión se prepara o está en curso, Mjolnir no inicia ninguna copia de recuperación ni actualización del worker para esa sesión; una copia que ya estaba en curso cuando empieza la revisión se termina primero. Las copias y actualizaciones aplazadas empiezan en cuanto se cierra la revisión.

Si Mjolnir se reinicia durante una revisión, los workers de los revisores siguen en ejecución. El daemon de reemplazo restaura el destino capturado, las sesiones de los revisores y los resultados completados, y luego continúa el grupo. Un resultado repetido no duplica los hallazgos ni aprueba el árbol dos veces. Las revisiones interrumpidas antes de que se pudiera guardar su grupo quedan sin revisar en lugar de ampliar la cobertura.

El tráfico de revisión se carga al perfil de revisor seleccionado. Un ID de perfil distinto puede seguir compartiendo los límites de la cuenta con el perfil principal. Consulta [configuración](/es/configuration/#revisión-automática-review) para los detalles del esquema.
