---
title: Perfiles y harness
description: Configurar las cuentas, las credenciales, las skills, los entornos de ejecución y los informes de cuota de Codex (incluidos Amazon Bedrock y los proveedores de modelos personalizados), Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH y Antigravity.
sourceHash: "c7e938c24cf9"
---

Un perfil conecta Mjolnir con un harness de agente de código instalado y con una cuenta.
Crea varios perfiles para varias cuentas, aunque usen el mismo
harness. Cada sesión nueva o reanudada elige un perfil; el ID del perfil es también
la fila que se muestra en el panel Perfiles del tablero.

Los perfiles apuntan a directorios personales de harness del lado del controlador. No fijan un modelo ni un
esfuerzo de razonamiento. Elígelos en cada sesión con `/model` y `/effort`, para que las
opciones disponibles puedan venir del catálogo actual del proveedor.

Configura los subagentes de Mjolnir en **Configuración → Subagentes**. Establece un modelo y,
cuando se ofrezca, un esfuerzo para las tareas **Sencillo**. **Sutil** es opcional; si
lo estableces, elige un modelo más inteligente o un esfuerzo mayor que en Sencillo. Sutil
no se puede establecer sin Sencillo. Estas elecciones se aplican a todos los destinos
salvo que separes los destinos YOLO, como se explica más abajo.

Las sesiones padre usan **Sencillo** para tareas acotadas con un único camino claro,
como localizar y cartografiar código, ejecutar comandos exactos de compilación, de pruebas o de control,
y pequeñas ediciones mecánicas. Usan **Sutil** para implementaciones en varios archivos,
incluso a partir de un diseño ya cerrado, para ejecuciones operativas o resoluciones de problemas en varias etapas,
para diagnósticos ambiguos, para decisiones de diseño y para trabajo con un riesgo alto de errores sutiles.
Con solo **Sencillo** configurado, las sesiones padre delegan el trabajo acotado y
se encargan ellas mismas del trabajo más complejo.

**Oráculo** también es opcional, e independiente de los otros dos: un asesor de
solo lectura al que el agente puede preguntar. Establece un modelo
potente para las preguntas de solo lectura sobre las que el agente principal no está seguro; las sesiones
reciben entonces una herramienta `ask_oracle`, sea cual sea su elección de delegación. **Crear** y
**Mover…** muestran una fila Oráculo cuando hay un modelo establecido.

**Usar los mismos subagentes en todos los destinos** está marcada de forma predeterminada. Desmárcala para
dar a los destinos cuyo harness se ejecuta sin aprobaciones (los contenedores y los destinos bare
SSH con `permissions = "yolo"`) sus propias elecciones de Sencillo,
Sutil y Oráculo en **Subagentes de los destinos YOLO**. El límite máximo de
hijas simultáneas sigue siendo compartido. El grupo YOLO empieza vacío; un grupo vacío
significa que no hay subagentes de Mjolnir ni oráculo en los destinos YOLO. Volver a marcar la casilla
oculta el grupo y hace que sus valores no tengan efecto, pero los conserva: desmarca
la casilla más tarde para restaurar las mismas elecciones. Los destinos de contenedor no tienen restricciones
dentro de su límite de aislamiento, pero no tienen una opción de permisos YOLO, así que
usan las elecciones compartidas.

**Crear** y **Mover…** ofrecen **Nativos** (los propios subagentes del harness),
**Mjolnir** (hijas que Mjolnir inicia y sigue) y **Ninguno**. Mjolnir
requiere un perfil de Claude, Codex, DSH, OpenCode o Antigravity y una elección
de Sencillo configurada. Antigravity ofrece **Mjolnir** y **Ninguno**; los demás
harness ofrecen los tres.

En un perfil sin una elección recordada, **Crear** usa Mjolnir de forma predeterminada
cuando está disponible. Si Mjolnir no está disponible, usa Nativos en los harness que
tienen sus propios subagentes y Ninguno en Antigravity. **Mover…** conserva de forma predeterminada
la elección de delegación de la sesión.
OpenCode no admite la intervención durante el turno, así que el informe de una hija llega a una sesión padre de OpenCode cuando
termina su turno actual, no entre sus llamadas a herramientas. Un OpenCode anterior a 2.2.6
(por ejemplo, en un contenedor construido a partir de una imagen antigua) carga sus herramientas MCP
poco después de conectarse, así que el worker retiene su primer prompt durante 250 ms.
Con aprobaciones configuradas, OpenCode pregunta antes de cada llamada a `mj-agents`, y el
[guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir) la revisa, igual que revisa
cada llamada a herramienta de OpenCode que puede llegar fuera del espacio de trabajo.
Las sesiones existentes conservan su política registrada; dejar sin cambios la elección de Mover
la mantiene.

Consulta [Uso y cuota](/es/usage-and-quota/) para el Tablero de uso y la planificación de la cuota.

## Uso por sesión

Abre el menú del título **Perfiles** del tablero y elige **Uso por sesión**,
o búscalo en la paleta de comandos. Cada sesión padre muestra su uso registrado
por modelo y el coste estimado de la API, incluidos sus subagentes de Mjolnir. Las filas
se ordenan por coste total, de mayor a menor. La contabilidad conservada de los
subagentes destruidos sigue sumándose a su sesión padre.

El uso de los subagentes nativos de Claude también se suma cuando el puente informa de un
desglose por modelo. Estos recuentos incluyen llamadas internas como la compactación.
Los turnos registrados anteriormente que descartaron este desglose no se pueden dividir por modelo
de forma retroactiva.

El desplegable de perfiles empieza en **Todos**. Elegir un perfil cuenta solo los
turnos que se ejecutaron en ese perfil, estén donde estén en el árbol de subagentes de una sesión padre,
y los sigue mostrando bajo la sesión padre. Por ejemplo, una sesión de Claude
cuyos subagentes se ejecutaron en `codex2` aparece en `codex2` con el coste de
los turnos de esos subagentes. Las sesiones padre del perfil elegido aparecen aunque
no tengan uso en el período. Las versiones anteriores no registraban el perfil de cada turno,
así que sus turnos cuentan bajo el perfil que tenía la sesión en el momento de la
actualización, y el uso de los subagentes destruidos antes de la actualización solo aparece
en **Todos**. El gráfico muestra las últimas 24 horas de reloj. Haz clic en una barra para seleccionar
una hora, Ctrl-clic para alternar una hora, Mayús-clic para seleccionar un rango desde la
última hora en la que hiciste clic o Ctrl-clic, o Ctrl+Mayús-clic para agregar un rango.
Hacer Ctrl-clic desde el gráfico completo quita esa hora de la selección. Las
teclas de flecha seleccionan una hora; Enter restaura las 24. Marca **Incluir las sesiones
suspendidas** para incluir las sesiones padre inactivas. El informe se actualiza cada treinta
segundos, y **Actualizar** lo vuelve a cargar de inmediato.

Los costes suponen las tarifas estándar de tokens de la API base, incluidas las lecturas de caché y las
escrituras de caché predeterminadas, incluso para los perfiles de suscripción. Excluyen las herramientas y los recargos por velocidad,
región o contexto largo. Solo entran en las estimaciones los turnos completados con informes de uso
completos. Un **+** marca una contabilidad parcial, y **sin precio**
marca los modelos o contadores que no se pueden tarificar con la información registrada.

## Historial de cuota

Para el tablero y la selección de cuota, consulta [Uso y cuota](/es/usage-and-quota/). Los detalles de la base de datos que siguen son para una inspección avanzada.

Mientras el daemon está en ejecución, registra el resultado de cada actualización de la cuota en la
tabla `quota_history` de su base de datos `mj.sqlite3`. Los perfiles se actualizan normalmente
cada diez minutos; los límites de frecuencia del proveedor pueden alargar el intervalo. Las sondas manuales y
otras sondas solicitadas también contribuyen. El historial empieza con la primera actualización
después de la actualización de Mjolnir; los informes almacenados en caché anteriores no se rellenan. Las reutilizaciones de
la caché al iniciar no agregan muestras. El historial no caduca automáticamente y sobrevive a la
eliminación de sesiones o perfiles.

Cada fila tiene un `id`, un `profile_id`, un `harness`, una marca de tiempo
`sampled_at_epoch_seconds` (segundos Unix en UTC, al inicio de la actualización), una
`identity` de configuración con hash y un `body` JSON que contiene el informe de cuota
completo. La identidad distingue los cambios en el origen de la cuota de un perfil;
no identifica la cuenta de la suscripción. Los perfiles que comparten una cuenta
pueden informar de la misma asignación. Varias sondas pueden compartir una marca de tiempo; `id`
las distingue.

El informe conserva todas las ventanas, incluidas las asignaciones específicas de modelos, los porcentajes
restantes, el uso y los límites informados, las horas de restablecimiento y los restablecimientos acumulados cuando
están disponibles. Son las lecturas de cuota normalizadas, antes de completar los datos de restablecimiento
que faltan a partir de la caché o de sustituir las ventanas anteriores tras una sonda
fallida. También se conservan las lecturas sin cambios y los fallos. Los valores que faltan siguen siendo
desconocidos; los perfiles facturados por API y los que no informan no tienen ventanas de cuota. Un lector
de cuota puede reutilizar su propia respuesta reciente del proveedor; el muestreo no garantiza
una nueva medición del proveedor.

Por ejemplo, abre la base de datos con `sqlite3 -readonly /path/to/mj.sqlite3`
y enumera las ventanas de un perfil:

```sql
SELECT h.id, datetime(h.sampled_at_epoch_seconds, 'unixepoch') AS sampled_utc,
       h.identity, w.value ->> '$.label' AS window,
       w.value ->> '$.model_scope' AS model_scope,
       w.value ->> '$.remaining_percent' AS remaining_percent,
       w.value ->> '$.used' AS used, w.value ->> '$.limit' AS allowance,
       w.value ->> '$.duration_seconds' AS duration_seconds,
       w.value ->> '$.resets_at_epoch_seconds' AS resets_at_epoch_seconds,
       h.body ->> '$.banked_resets' AS banked_resets,
       h.body ->> '$.error' AS error,
       h.body ->> '$.extra' AS note,
       h.body ->> '$.rate_limited_until_epoch_seconds' AS probe_held_until
FROM quota_history h
LEFT JOIN json_each(h.body, '$.windows') w ON true
WHERE h.profile_id = 'codex'
ORDER BY h.sampled_at_epoch_seconds, h.id, w.key;
```

La unión izquierda incluye las sondas fallidas y los informes sin ventanas. Para el análisis
de costes, compara las disminuciones dentro de la misma identidad de configuración, ventana,
ámbito de modelos y período de restablecimiento con las estimaciones de coste de la API de **Uso por sesión**
para ese perfil y ese período. Las asignaciones cortas y semanales se solapan; no las
sumes. Los restablecimientos, el uso de restablecimientos acumulados, los porcentajes redondeados, los huecos entre
muestras, los informes de tokens incompletos y el uso de la cuenta fuera de Mjolnir limitan la
precisión. Un restablecimiento entre sondas puede ocultar consumo. El historial no registra
el precio de la suscripción ni los cambios de plan, así que proporciónalos por separado. Dado un
período comparable, el descuento efectivo es
`1 - subscription cost / estimated API cost` cuando el coste estimado de la API es
positivo. Estimar un plan usado por completo a partir de una cuota usada parcialmente también supone
que la combinación de modelos y el cobro de la cuota siguen siendo comparables.

## Harness compatibles

| Harness | `kind` | Variable del directorio personal | Directorio personal habitual | Marcador de autenticación | Aprobaciones del guardián en un destino sin aislamiento |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | `CODEX_HOME` | `~/.codex` | `auth.json`, o `config.toml` para un proveedor con clave de API | sí |
| Claude Code | `claude` | `CLAUDE_CONFIG_DIR` | `~/.claude` | `.credentials.json` | sí |
| Kimi Code | `kimi` | `KIMI_CODE_HOME` | `~/.kimi-code` | `credentials/kimi-code.json` | sí (guardián de Mjolnir) |
| Grok Build | `grok` | `GROK_HOME` | `~/.grok` | `auth.json` | sí |
| Muse Code | `muse` | `XDG_CONFIG_HOME` (padre del directorio personal) | `~/.config/muse` | `auth.json` | sí |
| Muse Code (ACP nativo) | `muse-native` | `XDG_CONFIG_HOME` (padre del directorio personal) | `~/.config/muse` | `auth.json` | sí (el juez de aprobaciones de Muse) |
| OpenCode | `open-code` | `XDG_CONFIG_HOME` (padre del directorio personal) | `~/.config/opencode` | un inicio de sesión en `opencode.db`, o una clave de proveedor en el entorno | sí (guardián de Mjolnir) |
| DSH | `dsh` | `DSH_ACP_DATA_DIR` | `~/.dsh` | `DEEPSEEK_API_KEY` guardada en DSH, o en el entorno | sí (guardián de Mjolnir) |
| Antigravity | `antigravity` | `MJ_ANTIGRAVITY_HOME` | `~/.gemini` | `antigravity-cli/antigravity-oauth-token` | sí (guardián de Antigravity) |

`muse` y `muse-native` controlan la misma
instalación de Muse Code, a través del puente externo `@brokkai/muse-acp` y
a través del propio subcomando `muse acp` de Muse, respectivamente; mantienen perfiles
separados y sesiones separadas, y la detección automática solo agrega `muse`. Un
perfil cuyo `kind` es `mimo`, del harness MiMo Code ya retirado, se ignora
con una advertencia cuando se carga la configuración y se elimina del archivo en
el siguiente guardado. Codex puede usar sus proveedores integrados de Amazon
Bedrock; consulta [Codex en Amazon Bedrock](#codex-en-amazon-bedrock). También puede
autenticarse con una clave de API ante un proveedor personalizado; consulta
[Codex con un proveedor personalizado](#codex-con-un-proveedor-personalizado).

Una sesión nunca se ejecuta desde el propio directorio personal del perfil. Cada sesión, en cualquier
destino, incluido un entorno de ejecución bare en esta máquina, se ejecuta desde una copia preparada del
directorio personal que pertenece a la sesión, y la variable del directorio personal del harness apunta a
esa copia. Consulta [Qué contiene el directorio personal preparado de una sesión](#qué-contiene-el-directorio-personal-preparado-de-una-sesión).

La configuración del primer inicio y **Detectar perfiles** comprueban primero la variable del directorio personal y luego
buscan en la ubicación habitual. La detección también trata una clave de API presente en el entorno con el que se inició
Mjolnir como señal de instalación de un harness que se autentica sin
inicio de sesión, como `DEEPSEEK_API_KEY` para DSH. Un directorio personal detectado se convierte en la
ruta `home` explícita en `config.toml`; las sesiones posteriores usan esa ruta
configurada.

Kimi Code, OpenCode y DSH no tienen un guardián propio. Kimi Code pregunta
antes de usar herramientas según sus reglas de permisos, OpenCode pregunta antes de cada
llamada a herramienta que puede llegar fuera del espacio de trabajo (un hook que Mjolnir agrega con
aprobaciones configuradas, ya que el comportamiento predeterminado de OpenCode no pregunta nada), y DSH
pregunta antes de cada escritura, comando y llamada a herramienta MCP que no sea de Mjolnir,
pero los tres ejecutan comandos en el host sin sandbox. En un destino sin aislamiento, el
[guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir) responde a las solicitudes de permiso
que llegan a Mjolnir desde cualquier harness. Un modelo Jev local, Wolf Defender, puede
aprobar las acciones cortas que puntúa como muy alineadas con tu tarea. Las demás
acciones van al modelo auxiliar directo configurado o, cuando no hay ninguno configurado, a una revisión aparte
con el harness y el modelo de la sesión. Estos revisores
reciben instrucciones del proyecto acotadas procedentes de `AGENTS.md`. Cualquier perfil puede
[desactivarlo](#desactivar-el-guardián-de-mjolnir).
El guardián nativo de Muse es
la revisión automática de muse-acp, o el propio juez de aprobaciones de Muse en un perfil
`muse-native`; consulta [Limitaciones de los harness](#limitaciones-de-los-harness).
Los entornos de ejecución de contenedores y las máquinas
EC2, en cambio, ejecutan cualquier harness sin restricciones dentro del límite
de aislamiento. Consulta
[Destinos](/es/targets/) y [Límites de seguridad](/es/security/).

## Antigravity

Mjolnir fija Antigravity 1.5.15 para su entorno de ejecución gestionado. El ejecutable es
`agy`; una instalación ya presente debe estar en el PATH o en `~/.local/bin/agy` en
el destino. La detección de perfiles comprueba `MJ_ANTIGRAVITY_HOME` y `~/.gemini`;
usa **Iniciar sesión** en Perfiles de agente o `mj login --profile <profile>` para iniciar sesión.
Las sesiones usan un directorio personal preparado, no directamente el directorio personal del perfil.

Antigravity informa de los grupos de cuota de Google para Gemini, Claude & GPT y, cuando
se informa por separado, Argon. Mjolnir selecciona la cuota según el grupo
del modelo. Establece `third_party_models = false` en un perfil de Antigravity para excluir
el grupo Claude & GPT y sus modelos. En los destinos con aprobaciones configuradas,
el modo Auto de Antigravity usa su propio revisor para los comandos que salen del sandbox
de su terminal; los destinos sin restricciones usan su modo de omisión de permisos. Consulta
[Límites de seguridad](/es/security/). Antigravity ofrece la delegación de Mjolnir o
Ninguno, no una elección de subagentes Nativos.

## Codex en Amazon Bedrock

Codex 0.159.1 incluye los proveedores integrados `amazon-bedrock` y
`amazon-bedrock-runtime`. Selecciona uno directamente en el `config.toml` del directorio personal
del perfil; no necesita una tabla `[model_providers.<id>]`, `base_url`,
`wire_api` ni una clave de API. Codex firma las solicitudes con AWS SigV4 usando su cadena de
credenciales de AWS, que puede usar credenciales del entorno, un perfil de AWS o un
rol de instancia de EC2.

Para GPT-6 Luna mediante un perfil de inferencia de Bedrock Runtime, pon esto en
`/home/ubuntu/.codex-bedrock/config.toml`:

```toml
model = "global.openai.gpt-6-luna"
model_provider = "amazon-bedrock-runtime"
model_reasoning_effort = "high"

[model_providers.amazon-bedrock-runtime.aws]
region = "us-east-1"
```

`aws.region` es una sustitución opcional de Codex. Codex también puede leer
`AWS_REGION` o `AWS_DEFAULT_REGION`. Configura el perfil de Mjolnir así:

```toml
[profiles.bedrock-luna]
kind = "codex"
home = "/home/ubuntu/.codex-bedrock"

[profiles.bedrock-luna.environment]
AWS_REGION = "us-east-1"
AWS_DEFAULT_REGION = "us-east-1"
```

Mjolnir pasa las entradas de entorno del perfil al harness en los destinos locales, de contenedor
y remotos. Usa `{ from_env = "AWS_PROFILE" }` para un nombre de perfil de AWS
tomado del entorno con el que se inició Mjolnir, o `{ from_secret = "NAME" }` para
claves de acceso o tokens de sesión de AWS. Los archivos de configuración y de credenciales de AWS indicados
por `AWS_CONFIG_FILE` y `AWS_SHARED_CREDENTIALS_FILE` deben existir en el destino
donde se ejecuta Codex. Un rol de instancia de EC2 no necesita variables de claves ni archivos
de credenciales. Para las sesiones de Podman en EC2, establece en `2` el límite de saltos de la respuesta
de metadatos de instancia del host para que el contenedor pueda llegar a IMDS, y deja
`AWS_EC2_METADATA_DISABLED` sin definir o en false.

La cuenta de AWS debe tener habilitado el acceso al modelo de Bedrock y al
perfil de inferencia solicitados. `mj models --profile bedrock-luna` pide a Codex su
catálogo integrado de Bedrock; Mjolnir no intenta obtener `/models` con una clave
de API. Si Codex no informa de ningún modelo, el comando lo indica y el `model` configurado
en `config.toml` sigue siendo el modelo predeterminado del perfil.

### Limitar las credenciales de AWS que reciben las sesiones

De forma predeterminada, las sesiones de contenedor y SSH de un perfil de Bedrock reciben una copia de las
credenciales de AWS del host controlador, así que el código de una sesión puede hacer todo lo que pueda
esa identidad. Para dar a cada sesión credenciales limitadas a un único rol de IAM,
agrega una tabla al perfil. Funciona igual para los perfiles de Bedrock de Claude Code y de
Codex:

```toml
[profiles.bedrock-luna.aws]
role_arn = "arn:aws:iam::123456789012:role/mj-bedrock-session"
# session_policy = '{"Version":"2012-10-17","Statement":[...]}'
# session_policy_arns = ["arn:aws:iam::aws:policy/AmazonBedrockReadOnly"]
# duration_seconds = 3600
# source_identity = true
```

Mjolnir asume el rol (`sts assume-role` de AWS) con el inicio de sesión de AWS del host para
cada sesión, llama a la sesión del rol `mj-<session id>` para que CloudTrail muestre
qué sesión hizo cada llamada, e instala las credenciales temporales en la
sesión. Las renueva cuando ha pasado la mitad de su vida útil. Las credenciales propias
del host se quedan en el controlador.

`session_policy` (JSON en línea) y `session_policy_arns` (políticas gestionadas)
restringen aún más el rol para la sesión; solo pueden quitar permisos,
nunca agregarlos. Si no se define ninguna de las dos, Mjolnir usa una política integrada que permite
invocar y enumerar modelos de Bedrock y nada más. `duration_seconds`
usa de forma predeterminada el valor predeterminado de AWS, 3600, y puede ir de 900 hasta la duración máxima de sesión
del rol; AWS rechaza otros valores. `source_identity = true` también establece
`SourceIdentity` de AWS, que la política de confianza del rol debe permitir con
`sts:SetSourceIdentity`.

El inicio de sesión de AWS del controlador (el `AWS_PROFILE` del perfil, o el predeterminado) necesita
`sts:AssumeRole` sobre el rol, y la política de confianza del rol debe nombrar ese inicio de sesión.
`mj doctor` asume el rol una vez para comprobarlo. Si AWS lo rechaza, una sesión nueva
no se inicia y muestra el error de AWS y lo que hay que cambiar. Una sesión en ejecución conserva las
credenciales limitadas que emitió Mjolnir hasta que caducan, y se le retiran todas las demás credenciales
de AWS que tenga (las propias del host, de antes de que agregaras el rol);
el resto de la sincronización de la sesión continúa y se informa del fallo. También puedes quitar la tabla para volver a
copiar las credenciales del host. Una tabla que no se puede aplicar a una sesión
no tiene efecto en ella: las sesiones se inician sin ella, con un aviso que indica el
motivo, y `mj doctor` lo advierte, por destino. Los motivos son un perfil que no
se autentica con la cadena de credenciales de AWS, un destino local sin aislamiento (lee los
archivos de AWS propios del host), una máquina EC2 (usa su rol de instancia) y un destino
o perfil cuyo entorno define su propio perfil o sus propias credenciales de AWS. Esto solo se aplica a las sesiones
de contenedor y SSH que reciben credenciales sincronizadas: las sesiones locales sin aislamiento leen directamente los
archivos de AWS del host, las sesiones de EC2 usan su rol de instancia, y una clave de API de Bedrock
(`AWS_BEARER_TOKEN_BEDROCK`) no está cubierta. La tabla se edita en
`config.toml`; Configuración la conserva, pero todavía no ofrece un formulario para ella.

## Codex con un proveedor personalizado

Un perfil de Codex no tiene por qué hablar con OpenAI. El propio `config.toml` de Codex
decide qué servicio usa, y Mjolnir copia ese archivo sin cambios en el directorio personal
preparado del perfil. Apúntalo a otro servicio que hable la API Responses
y el perfil se ejecuta a través del mismo puente de Codex que cualquier otro, sin
`mj login` y sin OAuth.

Escribe el proveedor en el `config.toml` del directorio personal del perfil. Este ejemplo usa
el GLM Coding Plan de Z.ai:

```toml
model = "glm-5.3"
model_provider = "zai"
model_reasoning_effort = "high"

[model_providers.zai]
name = "Z.ai coding plan"
base_url = "https://api.z.ai/api/v1"
env_key = "ZAI_API_KEY"
wire_api = "responses"
```

`wire_api` debe ser `responses`; Codex ya no admite la forma
chat-completions. `env_key` indica la variable de entorno que lleva la clave de API. Igual
que con Codex por sí solo, basta con exportar esa variable: cuando el perfil no
la define, Mjolnir la lee del entorno con el que se inició y la pasa
a la sesión. El perfil no necesita nada más que su directorio personal:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
```

El daemon solo ve las variables del entorno en el que se inició, así que
exporta la clave antes de ejecutar `mj`, y ejecuta `mj daemon restart` después de exportarla
en un shell nuevo. Para guardar la clave en un archivo, ponla en `secrets.toml`
junto a `config.toml` e indícala en el perfil; una entrada que define el perfil
siempre tiene prioridad sobre el entorno:

```toml
[profiles.glm.environment]
ZAI_API_KEY = { from_secret = "ZAI_API_KEY" }
```

Un perfil cuya clave no está definida en ninguno de los dos sitios no puede iniciarse: sus sesiones se
rechazan con un error que indica el perfil, la variable y cómo proporcionarla,
y `mj doctor` informa de lo mismo. El resto de la configuración, el daemon y
todos los demás perfiles siguen funcionando.

Un proveedor puede, en cambio, incluir su clave en línea como `experimental_bearer_token`. Mjolnir
lee esa clave igual que lee `env_key`: el perfil queda autenticado,
el catálogo del proveedor se obtiene con la clave en línea y se prepara, se marca el revisor
del guardián, y el proveedor puede atender la cuota y el trabajo auxiliar. Es preferible
`env_key`, porque la forma en línea escribe la clave en el `config.toml` del perfil,
que se copia en cada directorio personal preparado y viaja con la
configuración.

Qué cambia en un perfil así:

- **Sin inicio de sesión.** `mj login` indica que el perfil se autentica con su clave
  de API y termina con un código distinto de cero. El perfil cuenta como configurado en cuanto existe su
  `config.toml` de Codex, así que `mj doctor` lo indica como autenticado sin ninguna
  línea de corrección. No hay ningún archivo de credenciales que caduque, se renueve o se sincronice en
  una sesión en ejecución.
- **Los modelos vienen del proveedor.** Mjolnir obtiene el catálogo de modelos del proveedor
  de `{base_url}/models` antes de cada lanzamiento y lo prepara como `models.json`
  junto al `config.toml` preparado. Sin él, Codex ofrecería los nombres de modelo integrados
  de OpenAI y los enviaría a tu proveedor. Si no se puede contactar con el proveedor, se prepara en su lugar
  el último catálogo que Mjolnir obtuvo para el perfil. Si
  `config.toml` define `model_catalog_json`, Mjolnir ignora el archivo que indica y
  apunta la configuración preparada a su propio catálogo; tu archivo nunca se
  modifica. Usa `models.json` para dar forma al catálogo.
- **Las revisiones del guardián se ejecutan con el modelo flash más reciente** que incluye el catálogo. Mjolnir
  marca esa elección en cada entrada del catálogo, para que un modelo de sesión pesado
  no sea también su propio revisor. Cuando el catálogo no incluye ningún modelo flash, Codex revisa
  con el modelo de la sesión. Cambia la elección con
  [`guardian_review_model`](#elegir-el-modelo-de-revisión-del-guardián).
- **El catálogo se queda en el directorio personal preparado.** Como cualquier sesión, la sesión
  se ejecuta desde una copia preparada del directorio personal del perfil, así que el catálogo generado nunca
  acaba en tu propio directorio de Codex.
- **La cuota** se informa para los hosts de Z.ai (`api.z.ai`) y Zhipu (`open.bigmodel.cn`),
  que publican las ventanas del Coding Plan. Un proveedor en cualquier otro host,
  como DeepSeek, tiene precio por uso, así que su perfil muestra `API` en la columna
  de cuota y cuenta como totalmente disponible al clasificar los perfiles de subagentes.
- **La inferencia auxiliar depende del proveedor.** Los perfiles de Z.ai no pueden proporcionar
  la compactación de transcripciones propia de Mjolnir. Los perfiles de DeepSeek sí pueden, usando su
  endpoint de chat-completions; consulta [Durabilidad y recuperación](/es/durability/).

### Proveedores que sirven una lista de modelos simple

Algunos proveedores responden a `GET {base_url}/models` con el propio formato de catálogo de Codex,
`{"models": [...]}`, que incluye una descripción completa de cada modelo. Z.ai es uno
de ellos. La mayoría de los proveedores compatibles con OpenAI responden, en cambio, con la lista simple
de OpenAI, `{"object": "list", "data": [{"id": "..."}]}`, que solo incluye los ID de
los modelos. DeepSeek es uno de estos:

```toml
model = "deepseek-flash"
model_provider = "deepseek"
model_reasoning_effort = "high"

[model_providers.deepseek]
name = "DeepSeek"
base_url = "https://api.deepseek.com/v1"
env_key = "DEEPSEEK_API_KEY"
wire_api = "responses"
```

Mjolnir acepta ambas formas. Para una lista simple, crea una entrada de catálogo por cada ID
con valores predeterminados conservadores: una ventana de contexto de 128 000 tokens, la herramienta de shell simple
y ningún nivel de razonamiento, para que una sesión con un modelo así no ofrezca ninguna elección de esfuerzo
en lugar de ofrecer una que el proveedor rechazaría. Los modelos DeepSeek V4
(`deepseek-v4-*`) reciben, en cambio, su ventana de 1 000 000 de tokens y se compactan
automáticamente a los 800 000 tokens, el mismo punto que usa el propio harness de DeepSeek.

Los informes de cuota son independientes del catálogo y solo cubren los hosts de Z.ai (`api.z.ai`) y
Zhipu (`open.bigmodel.cn`). Un perfil de cualquier otro proveedor, como
DeepSeek, muestra `API` en la columna de cuota, porque tiene precio por uso en lugar
de una ventana de suscripción. Las sesiones con él se ejecutan con normalidad.

Un perfil de DeepSeek también puede proporcionar inferencia auxiliar para el trabajo propio de Mjolnir,
como la compactación de transcripciones. Tiene la prioridad más baja para ese trabajo y
usa el modelo `deepseek-*flash*` más reciente del catálogo combinado. Un perfil de Z.ai (GLM)
no proporciona inferencia auxiliar. Consulta
[Durabilidad y recuperación](/es/durability/).

### Ajustar el catálogo con tu propio `models.json`

Pon un `models.json` en el directorio personal del perfil para corregir o ampliar lo que anuncia el proveedor.
Usa el formato de catálogo de Codex. Cada entrada se empareja con el catálogo
obtenido por `slug`; los campos que escribes reemplazan los de la entrada obtenida y
todos los demás campos se conservan. Un `slug` que el proveedor no incluyó se agrega al
catálogo. Por ejemplo, para dar al modelo de razonamiento de DeepSeek sus dos niveles de esfuerzo:

```json
{
  "models": [
    {
      "slug": "deepseek-v4-pro",
      "supported_reasoning_levels": ["low", "high"]
    }
  ]
}
```

Mjolnir combina este archivo con el catálogo obtenido en cada lanzamiento y escribe
el resultado combinado como el `models.json` preparado. Tu propio archivo nunca se edita.
Una clave `model_catalog_json` en el `config.toml` de Codex se ignora: la configuración
preparada se apunta en su lugar al catálogo de Mjolnir, así que la clave nunca llega
a un destino como una ruta dentro de tu propio directorio personal.

### Elegir el modelo de revisión del guardián

Establece `guardian_review_model` en el perfil para decidir qué modelo revisa una
acción escalada:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
guardian_review_model = "glm-5.3"
```

Los valores aceptados son:

- `newest-flash`, el valor predeterminado cuando la opción no está: revisa el modelo flash más reciente
  del catálogo combinado. Las versiones se comparan numéricamente, así que `glm-5.10-flash`
  es más reciente que `glm-5.3-flash`.
- `session`: no se marca nada, así que Codex revisa con el modelo que esté ejecutando la
  sesión. Esto cuesta más y es la opción a la que recurrir cuando el modelo pequeño de un
  proveedor revisa mal, por ejemplo denegando acciones inofensivas.
- Cualquier slug de modelo del catálogo combinado, como `glm-5.3` arriba. Un slug que el
  catálogo no incluye hace fallar el lanzamiento con un error que indica el slug y los
  slugs que sí incluye el catálogo, en lugar de revisar en silencio con otra cosa.

La opción solo se aplica a un perfil de Codex con un proveedor personalizado, porque
Mjolnir solo genera un catálogo para estos. Establecerla en cualquier otro perfil es un
error de configuración.

## Limitar los modelos que ofrece un perfil

Algunos harness anuncian catálogos muy grandes. OpenCode con una clave de OpenRouter
incluye varios cientos de modelos, y todos aparecen en los selectores de modelo de las sesiones,
en las elecciones de subagentes, en las plazas de revisión y en Autoconfigurar. OpenCode ignora la
`whitelist` y la `blacklist` de su propio proveedor, así que Mjolnir tiene su propia lista. Establece `models`
en el perfil con los valores exactos de los modelos que quieres que se ofrezcan:

```toml
[profiles.ds8bit]
kind = "open-code"
home = "/home/me/.opencode-ds8bit"
models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]
```

`mj models --profile ds8bit --unrestricted` muestra todos los valores que el perfil
anuncia, ignorando `models`. Sin `--unrestricted`, `mj models` muestra lo que
ofrece Mjolnir. Un perfil sin `models`, o con una lista vacía, ofrece
todo lo que anuncia. También puedes editar la lista en Configuración, en
**Modelos ofrecidos** del perfil.

El modelo actual del perfil se sigue ofreciendo aunque `models` lo omita, para que una
sesión nunca ejecute un modelo que su selector oculta. Las ediciones de `models` surten efecto
sin volver a detectar el catálogo del perfil. Un borrador de Configuración que cambia
solo `models` muestra la lista guardada en sus selectores hasta que guardas.

`mj doctor` advierte cuando un perfil activado anuncia más de 50 modelos y no tiene
lista `models`, e indica la línea que hay que agregar. También advierte de las entradas que el
perfil no anuncia y de un modelo actual que está fuera de la lista. La comprobación
lee el catálogo de un daemon en ejecución; sin ninguno, o mientras la detección sigue
en curso, indica «No comprobado» y no falla.

## Elegir el modo de permisos de Claude

En un entorno de ejecución que conserva las aprobaciones configuradas (un entorno de ejecución bare en esta máquina,
o en una máquina SSH con `permissions = "guardian"`), las sesiones de Claude se ejecutan de forma predeterminada en el
modo Auto de Claude Code: el propio clasificador de Claude aprueba o deniega
cada acción, sin preguntarte. Establece `claude_permission_mode` en un perfil de Claude
para elegir otro modo para sus nuevas sesiones:

```toml
[profiles.claude]
kind = "claude"
home = "/home/me/.claude"
claude_permission_mode = "manual"
```

| Valor | Modo de Claude Code | Comportamiento |
| --- | --- | --- |
| `auto` (predeterminado) | Auto | El clasificador de Claude decide cada acción. |
| `accept-edits` | Accept edits | Las ediciones de archivos se ejecutan; cualquier otra acción te pregunta. |
| `manual` | Manual (`default`) | Cada acción que necesita permiso te pregunta. |

También puedes establecerlo en Configuración, en **Modo de permisos de
Claude** del perfil de Claude. Cada sesión que lanza el perfil selecciona el modo cuando
se abre, incluso cuando se reanuda una sesión existente, así que un cambio se aplica a partir del
siguiente lanzamiento. Los entornos de ejecución que permiten todas las acciones (contenedores, máquinas EC2 y
máquinas SSH con `permissions = "yolo"`) siempre ejecutan Claude con
`bypassPermissions`, diga lo que diga esta opción. La opción solo se aplica a un
perfil de Claude; establecerla en cualquier otro perfil es un error de configuración.

## Desactivar el guardián de Mjolnir

En un entorno de ejecución que conserva las aprobaciones configuradas, el
[guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir) responde a las solicitudes
de permiso que llegan a Mjolnir desde cualquier harness, y te pregunta cuando no puede
decidir. Para responder tú mismo a las solicitudes pendientes, establece
`mjolnir_guardian = false` en el perfil:

La opción de nivel superior `[guardian].enabled` también debe estar activada para que se ejecuten las revisiones
del guardián de los perfiles. Establecerla en `false` desactiva el guardián de forma global.

```toml
[profiles.opencode]
kind = "open-code"
home = "/home/me/.config/opencode"
mjolnir_guardian = false
```

El harness sigue preguntando antes de las mismas acciones, y cada solicitud abre
el formulario de permisos de Mjolnir. También puedes desactivar **Guardián de Mjolnir** en
Configuración, en la página del perfil. Cada sesión que lanza el perfil lee la
opción cuando se inicia, incluso cuando se reanuda una sesión existente, así que un
cambio se aplica a partir del siguiente lanzamiento. La opción está disponible en todos los
perfiles. El harness sigue aplicando sus propias reglas de aprobación y su revisor
nativo. Los entornos de ejecución sin restricciones omiten el guardián de Mjolnir.

## Archivos de los perfiles de Codex

Codex lee archivos de perfil junto a su `config.toml`: `codex -p ds` superpone
`$CODEX_HOME/ds.config.toml` a `config.toml`. Mjolnir ofrece cada uno de esos archivos
como un perfil propio, así que lo eliges al crear una sesión, en el paso
**Perfil** o con `mj new --profile codex-ds`.

Al iniciar `mj` se detectan los archivos. Por cada `<name>.config.toml` de un directorio personal de Codex
detectado, agrega un perfil llamado `codex-<name>` que usa el mismo directorio personal con
`codex_profile` definido. También puedes escribir uno tú mismo:

```toml
[profiles.codex-ds]
kind = "codex"
home = "/home/me/.codex"
codex_profile = "ds"
```

El puente con el que Mjolnir ejecuta Codex inicia `codex app-server`, que rechaza
`--profile`. Por eso Mjolnir superpone el archivo él mismo, como hace Codex. Las tablas se combinan
clave por clave a cualquier profundidad, y cualquier otro valor del archivo de perfil reemplaza
el de `config.toml`. El resultado combinado se escribe en el `config.toml`
preparado de cada sesión. Tus propios archivos nunca se editan.

Todo lo que Mjolnir lee de la configuración de Codex usa el resultado combinado: el
proveedor de modelos, cómo se autentica el perfil, el catálogo de modelos del proveedor,
la cuota y el modelo predeterminado. Un `ds.config.toml` que cambia
`model_provider` a un [proveedor personalizado](#codex-con-un-proveedor-personalizado) recibe
el catálogo y el tratamiento de la clave de ese proveedor, mientras que el perfil `codex` simple conserva
los suyos.

El nombre debe estar formado por letras ASCII, dígitos, `-` o `_`, como exige `codex -p`.
Cuando el archivo indicado falta o no se puede analizar, el perfil no se puede usar y
`mj doctor` y cada lanzamiento lo indican. Codex, en cambio, se ejecutaría en silencio sin el
archivo.

## Configurar un perfil

La forma mínima es:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
```

Los perfiles están activados de forma predeterminada. Establece `enabled = false` para conservar la
configuración de un perfil sin permitir que Mjolnir lo seleccione o lo sondee:

```toml
[profiles.codex-standby]
enabled = false
kind = "codex"
home = "/home/me/.codex-standby"
```

Un perfil desactivado se omite de las elecciones de nueva sesión, reanudación, traslado, revisión, inicio de sesión, importación,
cuota y modelo auxiliar. Las sesiones que ya se están ejecutando con ese perfil
siguen funcionando. Vuelve a activarlo antes de empezar trabajo nuevo con él.

Los selectores de nueva sesión y de reanudación también omiten un perfil que no está disponible:
uno desde el que un harness no puede iniciarse (por ejemplo, porque su clave de API no está definida), o uno
cuyo agente ha desaparecido, es decir, su directorio personal ya no existe y su
comando no está en el `PATH`. El selector lo nombra debajo de la lista con el motivo
y la solución. Mjolnir lo comprueba cuando se inicia el tablero y cada vez que se abre un selector,
y el perfil vuelve en cuanto una comprobación lo encuentra de nuevo. Cada comprobación
también agrega un perfil para un agente instalado después de que se escribiera
la configuración.

Los controles opcionales de entorno y compactación son útiles para instalaciones no estándar
en los destinos:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
context_window_bytes = 131072

[profiles.codex-work.environment]
PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
PROVIDER_SETTING = "value"
```

`home` no puede estar vacío; usa una ruta absoluta del lado del controlador. Las claves
de entorno no pueden estar en blanco ni contener `=`, y la propia variable del directorio personal del harness no
se puede sustituir ahí. `context_window_bytes`, cuando está presente, debe ser como mínimo
32768. Es un presupuesto conservador de bytes que se usa cuando Mjolnir tiene que compactar una
transcripción entre harness; no es una afirmación sobre los tokens del modelo.

Para la tabla completa de campos y validaciones, consulta la
[referencia de configuración](/es/configuration/).

Un perfil de Codex que inicia sesión con ChatGPT nunca recibe una clave de API. Mjolnir
elimina `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` y
`OPENAI_BASE_URL` del entorno de su harness en todos los destinos, dondequiera que
se hayan definido: en la configuración del perfil o del destino, en el perfil de shell del destino o
en una imagen de contenedor. De lo contrario, Codex podría usar la clave en lugar del inicio de sesión.
El registro del worker indica cuándo eliminó una. Un perfil inicia sesión con ChatGPT salvo que
su `config.toml` indique un proveedor de modelos personalizado o su `auth.json` registre
`"auth_mode": "apikey"`. Esos perfiles conservan las variables.

### Detección del PATH

En cada entorno de ejecución bare, ya sea en esta máquina, en una máquina SSH o en una máquina
EC2, cada worker realiza una sonda acotada del shell de la cuenta y
lo inicia como lo hace un terminal: como un shell de inicio de sesión interactivo (`zsh -l -i`
para zsh, `bash -l -i` para bash, y `argv[0]` de inicio de sesión con `-i` para tcsh o csh).
La sonda parte de un entorno vacío, así que
nada de lo que exportó el proceso que lanzó Mjolnir se filtra a la sesión, pero
lee los mismos archivos de inicio que lee un terminal. Las herramientas que un gestor de versiones
agrega al `PATH` —nvm, pyenv, asdf, mise, volta, sdkman o Homebrew en Linux—
son, por tanto, visibles para las sesiones sin configuración adicional.

Los alias y las funciones del shell no son variables de entorno, así que nunca
llegan a una sesión. Un `PATH` explícito en `[profiles.<id>.environment]` tiene prioridad sobre la
sonda. Los comandos de shell `!` que pide el agente son distintos: se ejecutan intencionadamente
mediante `bash -lc` en el entorno de inicio de sesión del usuario de la sesión.

Los cambios en la configuración de un perfil surten efecto después de que se reinicie el worker o se reanude la
sesión. La conciliación de credenciales y de skills tiene su propia vía de sincronización en vivo,
que se describe más abajo.

## Iniciar sesión

El flujo guiado **Configurar gestionado** crea un directorio personal de perfil en
`<config dir>/profiles/<profile-id>/<harness>`, donde `<config dir>` es
`~/.config/mjolnir` en Linux o la ruta de `MJ_CONFIG_DIR`. Estos directorios personales
pertenecen a Mjolnir, así que su harness fijado puede crear o migrar el inicio de sesión de forma segura
sin tocar una instalación de agente existente. El mismo flujo está disponible
desde la incorporación del primer inicio cuando no se encontró ningún agente instalado.

Para Muse, configura `kind = "muse"` y un directorio personal que termine en `muse`, por ejemplo
`home = "/home/me/.config/muse"` o `/home/me/accounts/work/muse`. Usa
`kind = "muse-native"` con el mismo directorio personal para ejecutar el propio servidor ACP `muse acp` de Muse
en lugar del puente externo `muse-acp`. La detección
usa `$XDG_CONFIG_HOME/muse` cuando está definida. Mjolnir da a cada sesión una copia privada
de la configuración y guarda el historial nativo en el árbol `.data/muse/` de esa copia,
incluso en un entorno de ejecución bare en esta máquina. No sustituyas `XDG_CONFIG_HOME` ni
`XDG_DATA_HOME` en el entorno del perfil.

Para OpenCode, configura `kind = "open-code"` y un directorio personal que termine en `opencode`,
por ejemplo `home = "/home/me/.config/opencode"` o
`/home/me/accounts/work/opencode`. La detección usa `$XDG_CONFIG_HOME/opencode`
cuando está definida. OpenCode 2 guarda sus inicios de sesión en su base de datos, `opencode.db`, en su
directorio de datos: `$XDG_DATA_HOME/opencode` (o `~/.local/share/opencode`) para
tu propio `~/.config/opencode`, y `<home>/.data/opencode` para cualquier otro directorio personal.
Esa base de datos también contiene todas las sesiones de OpenCode, así que Mjolnir solo lee de ella los
inicios de sesión, en modo de solo lectura. Un inicio de sesión de OpenCode 1 en `auth.json`, en el directorio
de datos o en `<home>/.data/opencode`, donde Mjolnir lo guardaba para OpenCode
1, sigue llegando a las sesiones hasta que OpenCode 2 se hace cargo de ese directorio, igual que
lo traslada la propia actualización de OpenCode 2. Mjolnir da a cada sesión una copia privada
de la configuración con esos inicios de sesión, que la sesión importa al iniciarse, y guarda la
propia base de datos de la sesión en el árbol `.data/opencode/` de esa copia, incluso en
un entorno de ejecución bare en esta máquina. Un inicio de sesión que agregues, cambies o elimines llega a las
sesiones en ejecución en aproximadamente un minuto: cada una vuelve a cargar su sesión de OpenCode
en cuanto está inactiva, nunca durante un turno, y continúa la misma conversación.
Los inicios de sesión solo vienen del perfil; uno hecho dentro de una sesión dura hasta que esa
sesión se vuelve a cargar. Los puntos de control conservan la base de datos de la sesión sin sus inicios de sesión. No
sustituyas `XDG_CONFIG_HOME` ni `XDG_DATA_HOME` en el entorno del perfil.

OpenCode también inicia sesión en un proveedor a partir de una clave de su entorno, como
`DEEPSEEK_API_KEY` u `OPENROUTER_API_KEY`, sin ningún inicio de sesión. Igual que con
OpenCode por sí solo, basta con exportar la clave: cuando el perfil no la
define, Mjolnir lee todas las claves de proveedor que el OpenCode fijado lee del
entorno con el que se inició y las pasa a la sesión, junto con las
variables que un proveedor de tu `opencode.json` u `opencode.jsonc` enumera en
`env` y cualquier variable que ese archivo sustituya como `{env:NAME}`. Un inicio de sesión guardado
tiene prioridad sobre una clave del mismo proveedor, como en OpenCode. Exporta la clave
antes de ejecutar `mj`, y ejecuta `mj daemon restart` después de exportar una nueva;
`mj doctor` indica las claves que usa un perfil.

Mjolnir copia el `opencode.json` del perfil en cada sesión sin cambios y agrega
encima sus propias reglas de permisos, así que cualquier opción de OpenCode que contenga se aplica; con
aprobaciones configuradas, el
[hook del guardián de Mjolnir](/es/security/#el-entorno-de-ejecución-selecciona-la-política-de-ejecución)
también hace que pregunte una acción que tus reglas permiten, cuando puede llegar fuera del
espacio de trabajo. Por ejemplo, para establecer un
modelo predeterminado y enviar todas las solicitudes de OpenRouter para él a un único proveedor, sin
recurrir a otros:

```json
{
  "model": "openrouter/deepseek/deepseek-v4.1-flash-1017",
  "provider": {
    "openrouter": {
      "models": {
        "deepseek/deepseek-v4.1-flash-1017": {
          "options": {
            "provider": { "only": ["morph"], "allow_fallbacks": false }
          }
        }
      }
    }
  }
}
```

El objeto `provider` dentro de `options` es la preferencia de enrutamiento de proveedores
de OpenRouter, que se envía con cada solicitud. Los nombres de los proveedores son las etiquetas de endpoint que
enumera `https://openrouter.ai/api/v1/models/<model>/endpoints`, como
`morph` para `morph/fp8`.

Para DSH, configura `kind = "dsh"`, por ejemplo con
`home = "/home/me/.dsh"`. La detección acepta la propia CLI `dsh` de DeepSeek, su
directorio personal `~/.dsh` o `DEEPSEEK_API_KEY` en el entorno con el que se inició Mjolnir,
así que basta con una clave para que se ofrezca un perfil. DSH ejecuta
[dsh-acp](https://github.com/BrokkAi/dsh-acp) 0.8.2 de BrokkAi, que sirve el entorno de ejecución
oficial de DSH fijado a través de ACP. DSH se encarga de las llamadas al modelo, el bucle del agente, las herramientas,
los permisos, los clientes MCP, la persistencia de las sesiones y los plugins; dsh-acp se encarga del
protocolo ACP y de la proyección de reproducción. No es el harness de DeepSeek que las versiones
anteriores ofrecían como `kind = "deepseek"`; ese tipo sigue sin poder cargarse. El
directorio personal del perfil es `DSH_ACP_DATA_DIR`; Mjolnir pone el directorio personal nativo de DSH en su
subdirectorio `dsh-home/`. El directorio personal del perfil contiene un `AGENTS.md` opcional,
la proyección de sesiones de dsh-acp y ese estado nativo de DSH. dsh-acp lee
`AGENTS.md` por sí mismo desde el directorio de datos, el directorio de trabajo de la sesión y
cada raíz adicional del espacio de trabajo. Un `AGENTS.md` existente debe ser un archivo normal
en UTF-8 de 1 MiB como máximo. Mjolnir comprueba el archivo preparado del directorio de datos,
incluidas las notas que agrega para describir el entorno de una sesión de contenedor o EC2,
y se niega a iniciar una sesión cuyo archivo incumpla alguna de esas
reglas. El rechazo indica qué regla y por cuánto, y `mj doctor` informa del
propio archivo del perfil de la misma forma. Nada crea el directorio personal automáticamente, y
es opcional: una sesión prepara su propio directorio personal, que simplemente empieza sin un
`AGENTS.md`. Crea `~/.dsh` cuando quieras guardar instrucciones ahí o trasladar
el perfil; `mj doctor` lo indica como ausente hasta que lo hagas. Mjolnir prepara sus
instrucciones como el `AGENTS.md` del directorio de datos y borra
`DSH_ACP_SYSTEM_PROMPT` para que un shell de inicio de sesión del destino no pueda agregar un prompt duplicado.
El archivo preparado es el propio `AGENTS.md` del perfil más cualquier indicación que Mjolnir agregue
para la sesión: una nota sobre el entorno desechable en los destinos de contenedor y EC2,
notas sobre el almacenamiento del contenedor e instrucciones para los subagentes cuando se aplica la delegación
en subagentes. En un destino bare local o SSH sin nada de esto, es el archivo del perfil
sin cambios.

DSH se autentica con una clave de API de DeepSeek, `DEEPSEEK_API_KEY`. Mjolnir usa
la primera de estas fuentes que contenga una:

1. La clave guardada en el propio DSH, en `refs` dentro de `.credentials.yaml` en el
   directorio personal del perfil (el propio directorio personal de DSH, `~/.dsh` de forma predeterminada), tal como la escribe la configuración
   de Models de DSH. DSH rechaza ese archivo cuando cualquier otro usuario puede leerlo,
   así que en ese caso Mjolnir omite su clave, pasa a la siguiente fuente e indica el
   archivo (hazle `chmod 600`) cuando ninguna fuente tiene una clave.
2. `DEEPSEEK_API_KEY` en el entorno con el que se inició Mjolnir.
3. `DEEPSEEK_API_KEY` en `.env` en el directorio personal del perfil.
4. El `environment` del perfil, por ejemplo desde `secrets.toml`:

```toml
[profiles.dsh]
kind = "dsh"
home = "/home/me/.dsh"

[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
```

Cuando la detección agrega un perfil de DSH y el `secrets.toml` situado junto a `config.toml`
define `DEEPSEEK_API_KEY`, escribe esa entrada de `environment` por ti.

Las tres primeras son los lugares que lee DSH, así que una sesión usa la clave que usa el propio
`dsh`. Un inicio de sesión en una cuenta de DeepSeek no es una clave de API: dsh-acp no puede enviarlo,
así que un DSH con la sesión iniciada pero sin ninguna clave se rechaza con ese motivo.

No hay inicio de sesión interactivo, y `mj login` rechaza el perfil. Un perfil
sin la clave no puede iniciarse; la sesión rechazada y `mj doctor` indican cómo
proporcionarla. Otras opciones de dsh-acp pueden ir en `environment`:
`DEEPSEEK_BASE_URL` (predeterminado `https://api.deepseek.com`), `DEEPSEEK_MODEL`
(predeterminado `deepseek-flash`) y `DSH_ACP_MODELS` (predeterminado
`deepseek-flash,deepseek-v4-pro`). Mjolnir controla `DSH_ACP_DATA_DIR` (establece `home`
en su lugar), `DSH_ACP_DSH_HOME` (el estado nativo está bajo el directorio personal del perfil),
`DSH_ACP_SYSTEM_PROMPT` (pon las instrucciones en `AGENTS.md` en el directorio personal del perfil
en su lugar) y `DSH_ACP_PERMISSION_MODE` (lo decide el modo de permisos del destino).
Un perfil que define cualquiera de ellas en `environment` no se puede cargar.

Ejecuta:

```console
mj login --profile codex-work
```

También puedes iniciar sesión sin salir del tablero: pulsa `prefix+s` para abrir
Configuración, elige **Perfiles de agente**, selecciona un perfil y elige **Iniciar sesión**. Mjolnir
pasa el terminal al mismo flujo de inicio de sesión y reanuda el tablero cuando
termina. La lista Perfiles de agente muestra el estado de cada perfil guardado junto a él
—`signed in`, `signed out`, `credential expired` o los casos de clave de API y sin inicio
de sesión—, así que un perfil sin sesión iniciada es visible antes de que falle una sesión. Cuando Mjolnir
no puede examinar un inicio de sesión, la fila indica el motivo en su lugar (por ejemplo, el elemento del
Llavero de macOS de Claude Code). `credential expired` significa que el harness registró una
caducidad del token de acceso que ya ha pasado;
algunos harness lo renuevan automáticamente en el siguiente turno. El estado es una sonda local
de las credenciales, no una comprobación en vivo con el proveedor, así que un token revocado por el proveedor
sigue indicando `signed in` hasta que falla un turno. El botón está
disponible para los perfiles que ya existen en la configuración guardada y no tienen
ediciones sin guardar; guarda primero un perfil nuevo o modificado.

Cuando existe exactamente un perfil, se puede omitir `--profile`. Con varios
perfiles es obligatorio. Mjolnir define la variable del directorio personal seleccionado y el entorno
del perfil, instala el harness fijado exacto en su propia caché e inicia
ese harness como agente ACP. Lee los métodos que anuncia el puente:

| Harness | Qué hace `mj login` |
| --- | --- |
| Codex | `authenticate` de ACP para `chat-gpt` (navegador) o `api-key` (clave del entorno) |
| Claude Code | Sin métodos ACP; ejecuta `auth login` mediante la CLI de Claude instalada en el harness fijado de Mjolnir |
| Kimi Code | Ejecuta el método ACP que anuncia; recurre a `kimi login` solo cuando el puente no puede ejecutarse |
| Grok Build | Ejecuta `grok login` para su método `grok.com`; recurre a la CLI cuando el puente no puede ejecutarse |
| Muse Code | Ejecuta el método ACP `terminal` `muse-acp login` |
| OpenCode | Ejecuta el `opencode auth login --standalone` fijado |
| DSH | ninguno; `mj login` rechaza el perfil, que se autentica con `DEEPSEEK_API_KEY` |

Usa `--method <id>` cuando un puente anuncie varios métodos. Usa `--cli` para
omitir ACP y ejecutar el comando del harness que se encuentre en el `PATH`, que es el comportamiento de
las versiones anteriores. Un puente que no anuncia ningún método utilizable recurre a la
CLI de la misma instalación fijada. Se informa de un fallo dentro de un método ACP elegido
en lugar de intentar en silencio otro flujo.

En los harness con inicio de sesión por ACP, iniciar sesión instala o reutiliza el harness
fijado, así que el controlador no necesita una instalación aparte de ese
harness. Claude agent-acp no anuncia ningún método de inicio de sesión, así que Mjolnir ejecuta
`auth login` mediante la CLI de Claude de la instalación fijada. Un perfil
que apunta a tu propio directorio personal de OpenCode o de Muse inicia sesión, en cambio, mediante la CLI de ese
harness instalado: Mjolnir nunca ejecuta el binario fijado sobre una base de datos
de inicios de sesión que no le pertenece. Un perfil con su propio directorio personal gestionado por Mjolnir usa el
flujo fijado. Los perfiles con clave de API, y los perfiles cuyo harness está configurado para una
clave de API en lugar de un inicio de sesión nativo, no tienen inicio de sesión interactivo.

En macOS, Claude Code guarda su inicio de sesión en un único elemento del Llavero en lugar de en el
directorio personal ([anthropics/claude-code#20553](https://github.com/anthropics/claude-code/issues/20553)),
así que `mj login` para un perfil de Claude deja `CLAUDE_CONFIG_DIR` sin definir allí e
inicia sesión en ese único elemento. Todos los perfiles de Claude de un Mac lo comparten.
Mjolnir copia el inicio de sesión actual en el directorio personal preparado de una sesión cuando la sesión
se ejecuta en un contenedor o en otra máquina, donde el Llavero no está disponible.
El Llavero sigue siendo la fuente de autoridad en cada lanzamiento. Un token de configuración guardado tiene
prioridad. Para una sesión de contenedor de larga duración, es preferible el token de configuración, porque
la concesión OAuth copiada puede rotar mientras ambas copias siguen teniendo el mismo token
de renovación.

Después del inicio de sesión, Mjolnir compara el marcador de autenticación antes y después del
comando e indica si cambió. Una actualización correcta se concilia con las
sesiones activas mientras el daemon está en ejecución.

### Token de configuración de larga duración de Claude

La concesión OAuth normal de Claude rota. Un controlador y una sesión copiada pueden competir
por gastar el mismo token de renovación cuando caduca. Para las sesiones gestionadas de larga duración,
crea un token de configuración que no rote:

```console
mj login --profile claude-work --setup-token
```

Esto ejecuta `setup-token` mediante la CLI de Claude de la instalación fijada de Mjolnir,
lo verifica con `auth status` y lo guarda en el directorio de configuración de Mjolnir,
en:

```text
profiles/<profile-id>/claude-oauth-token
```

Las sesiones nuevas y reanudadas lo reciben como `CLAUDE_CODE_OAUTH_TOKEN`. Cubre las
solicitudes al modelo, no Claude Remote Control ni los conectores de claude.ai. Elimina ese
archivo para que el perfil vuelva a sus credenciales sincronizadas normales. `--setup-token` solo es
válido para los perfiles de Claude; es incompatible con `--method` y `--cli`.

## Qué contiene el directorio personal preparado de una sesión

Cada sesión se ejecuta desde un directorio personal preparado que le pertenece solo a ella. En un entorno de ejecución
bare en esta máquina es `workers/<session id>/profile` dentro del directorio de datos
de Mjolnir (`profiles/<session id>/muse` para Muse); en un contenedor,
`/var/lib/hel/profiles/<session id>`; y en una máquina SSH o una instancia EC2,
`~/.local/share/hel/profiles/<session id>`. La variable del directorio personal del harness, como
`CODEX_HOME` o `CLAUDE_CONFIG_DIR`, apunta a él, en macOS igual que en otros sistemas.
Cerrar la sesión lo elimina.

Mjolnir no copia un directorio personal completo. Solo copia esta lista de permitidos
del directorio personal del perfil:

| Harness | Entradas del directorio personal preparado |
| --- | --- |
| Codex | `auth.json`, `config.toml`, `AGENTS.md`, `instructions.md`, `rules/`, `skills/` |
| Claude Code | `.claude.json`, `.credentials.json`, `settings.json`, `CLAUDE.md`, `skills/`, `plugins/` |
| Kimi Code | `credentials/`, `config.toml`, `device_id`, `AGENTS.md`, `SYSTEM.md`, `mcp.json`, `skills/`, `agents/`, `plugins/` |
| Grok Build | `auth.json`, `config.toml`, `AGENTS.md`, `agent_id`, `skills/`, `plugins/` |
| Muse Code | `auth.json`, `settings.json`, `trust.json`, `AGENTS.md`, `skills/`, `rules/` |
| OpenCode | `opencode.json`, `opencode.jsonc`, `AGENTS.md`, `skills/` y los inicios de sesión de `opencode.db`, como `.data/opencode/mjolnir-credentials.json` |
| Antigravity | `antigravity-cli/antigravity-oauth-token`, `AGENTS.md`, `skills/` |
| DSH | `AGENTS.md`, `skills/` (se prepara, pero DSH no lee las skills) |

La preparación sigue los enlaces simbólicos: un archivo o un directorio enlazado se copia con el
contenido de su destino, aunque el destino esté fuera del directorio personal del harness. Un enlace
cuyo destino falta se omite con una advertencia, y un enlace que vuelve a un
directorio que ya se está copiando se omite, así que un bucle se copia una sola vez.

Los propios directorios `skills/synced/` y `skills/.trash/` de Claude Code, y el propio
`skills/.system/` de Codex, no se copian; consulta
[Sincronización de skills](#sincronización-de-skills).

Después, Mjolnir agrega sus propios archivos al directorio personal preparado:

- en localhost, la skill gestionada `mj` (consulta [Skills gestionadas](#skills-gestionadas));
- la réplica de la memoria del proyecto de la sesión, en `projects/`;
- para una sesión de Claude con subagentes de Mjolnir, o un subagente de Claude, el
  servidor MCP `mj-agents` en `.claude.json`, y una regla de permiso en
  `settings.json` para cada una de sus herramientas, para que Claude nunca pregunte antes de que un
  subagente devuelva su informe o de que una sesión padre inicie uno o espere a uno;
- para un perfil de Codex con un [archivo de perfil](#archivos-de-los-perfiles-de-codex), ese archivo
  combinado en `config.toml`;
- para un perfil de Codex con un proveedor personalizado, el `models.json` generado y
  la línea de `config.toml` que apunta a él;
- para Kimi Code en un destino distinto de esta máquina, el servidor MCP de historial `mj-memory`
  en `mcp.json`;
- para Muse, el perfil de permisos en su configuración;
- para OpenCode con una política sin restricciones, la opción `"permission": "allow"`
  en `opencode.json`;
- para cada sesión de OpenCode, reglas de permisos en `OPENCODE_CONFIG_CONTENT`
  que desactivan la herramienta `execute` de OpenCode, para que las herramientas de `mj-agents` sean
  herramientas normales llamadas `mj-agents_spawn`, etc., en lugar de ser accesibles solo
  mediante scripts, y, salvo que la sesión use la delegación propia de OpenCode
  (Nativos), su propia herramienta `subagent`, y que incluyen la aprobación de GitHub CLI
  y, con aprobaciones configuradas, desactivan las herramientas de OpenCode que nunca
  consultan sus permisos. OpenCode llama a una herramienta `<server>_<tool>`, así que otro
  servidor puede tener el mismo nombre que una herramienta de Mjolnir; por eso el worker nunca
  aprueba por sí mismo las solicitudes de OpenCode para las herramientas de Mjolnir, y con
  aprobaciones configuradas las revisa el
  [guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir);
- para OpenCode con aprobaciones configuradas, el plugin del guardián de Mjolnir en
  `OPENCODE_CONFIG_CONTENT`, cuyo hook de permisos se ejecuta después de las reglas de OpenCode
  y hace que pregunte una acción permitida que puede llegar fuera del espacio de trabajo;
- la aprobación de GitHub CLI en la propia configuración del harness, con aprobaciones
  configuradas: `rules/mj-gh.rules` para Codex, `config.toml` para Kimi Code y
  Grok Build, los prefijos de comandos de muse-acp para Muse Code y las concesiones de proyecto
  de agy para Antigravity. Claude Code recibe `Bash(gh:*)` en las `allowedTools`
  de cada solicitud de apertura de sesión, así que la concesión se limita a la sesión y no se
  edita ningún archivo de configuración. OpenCode lee sus documentos de configuración en orden
  y toma la última regla que coincide, así que su aprobación va en
  `OPENCODE_CONFIG_CONTENT`, el documento que Mjolnir proporciona en último lugar, donde una
  regla posterior de un proyecto o de un perfil no puede ocultarla. Las solicitudes de permiso de `gh`
  de DSH las responde el worker;
- para DSH, el `AGENTS.md` preparado en el `DSH_ACP_DATA_DIR` de la sesión (con
  `DSH_ACP_SYSTEM_PROMPT` borrada), y el `permission_mode` de dsh-acp en cada
  apertura de sesión: `ask` con aprobaciones configuradas, `allow` con una
  política sin restricciones;
- en un contenedor o en una instancia EC2, una nota en el archivo de instrucciones
  (`AGENTS.md` o `CLAUDE.md`) que indica que el entorno es desechable.

El historial, las cachés, las claves SSH y GPG, los archivos de configuración del shell, la configuración de la nube, el estado
del editor y las credenciales de los registros de paquetes no se copian simplemente porque estén
en tu directorio personal de usuario. Tampoco se copia el propio historial nativo del directorio personal del perfil,
y nada de lo que agrega Mjolnir se escribe nunca en el directorio personal del perfil. Un directorio personal
preparado aísla el estado del agente; no pone en un sandbox un proceso local sin aislamiento, que se ejecuta
con tu cuenta y puede leer todo tu directorio personal.

### Sesiones de versiones anteriores

Las versiones anteriores ejecutaban una sesión local de Codex, Kimi Code o Grok Build, y una
sesión de Claude Code en macOS, desde el propio directorio personal del perfil. Una sesión así que
siga abierta se sigue ejecutando desde ahí hasta que se suspende y se reanuda, o se
traslada, lo que la prepara como a cualquier otra. Hasta entonces, sus credenciales y skills no
se sincronizan.

Esas sesiones también dejaron sus réplicas de memoria del proyecto en `projects/hel-*` en
el directorio personal del perfil. Mjolnir no las elimina: varias instancias de Mjolnir pueden
compartir un directorio personal de perfil, y una instancia no puede distinguir una sesión detenida de otra
de una sesión terminada. La propia memoria del proyecto se guarda en el directorio de datos de Mjolnir,
así que puedes eliminar a mano un directorio `projects/hel-*` sobrante una vez
cerrada su sesión. En un directorio de proyecto de Claude Code, conserva las
transcripciones nativas de la sesión.

Los bytes de las credenciales solo viajan en mensajes directos del controlador al worker. Se
excluyen del diario de eventos duradero y de los archivos de recuperación. Las huellas digitales y las
marcas de tiempo de actualización pueden aparecer en los registros; el contenido de las credenciales, no.

## Servidores MCP

Un servidor MCP stdio agregado con `mj mcp add` está disponible para todas las sesiones, no
para un solo perfil de harness. Así es como una persona agrega un servidor de terceros como
Context7 o el índice de código de una empresa; las entradas puestas en un perfil de harness solo llegan a
ese harness y nunca a los subagentes ni a los revisores de Mjolnir.

```sh
mj mcp add context7 -- npx -y @upstash/context7-mcp
mj mcp add linear --env-from-secret LINEAR_API_KEY -- npx -y mcp-remote https://mcp.linear.app/mcp
mj mcp list
mj mcp remove context7
```

La misma lista está en Configuración, en **Sesiones › Servidores MCP**, en el tablero del
terminal y en el visor web, donde un servidor se puede agregar, editar o eliminar
y guardar como cualquier otra opción. Un valor escrito ahí en las variables de entorno
de un servidor se guarda como texto literal, y el visor web nunca muestra un
valor literal que ya tenga guardado; usa `mj mcp add --env-from-secret` o
`--env-from-env` para guardar en su lugar una referencia.

La configuración está en `[mcp.servers.<name>]` en `config.toml`, con
`command`, `args` opcional y `env` opcional. Las entradas de entorno admiten las
mismas formas literal, `{ from_env = "NAME" }` y `{ from_secret = "NAME" }` que
un perfil, así que las claves van en `secrets.toml` y no en el archivo de configuración.
Los nombres se limitan a letras ASCII, dígitos, `-` y `_`; `mj-agents`,
`mj-memory`, `mj-review` y `mj-util` están reservados para los servidores de Mjolnir.

Mjolnir pasa un servidor configurado a Codex, DSH, OpenCode, Grok, Muse y
Antigravity a través de ACP, y lo escribe en el `.claude.json` preparado o en el
`mcp.json` de Kimi para esos dos harness. Los subagentes y los revisores hijos lo reciben
mediante la misma configuración de lanzamiento. Las sesiones nuevas lo incorporan automáticamente;
aplícalo a una sesión en ejecución con `mj restart <session>` y a una detenida
con `mj resume <session>`. El comando debe existir en el destino de la sesión, así que
una sesión de contenedor o SSH necesita tener el servidor instalado ahí.

Un servidor configurado es de la persona, no de Mjolnir: Mjolnir no agrega ninguna regla
de aprobación para él. Claude y los demás harness preguntan por sus herramientas igual que lo harían por
un servidor del perfil, y Antigravity no lo autoriza. Solo las sesiones en localhost
reciben la skill gestionada `mj`, así que una sesión de contenedor no puede editar la
configuración del daemon; haz el cambio desde una sesión en localhost o en el
host del daemon.

## Historial nativo de las sesiones

Un harness escribe su propio registro de una sesión, como un rollout de Codex en
`sessions/` o una transcripción de Claude Code en `projects/`, en el directorio personal desde el que
se ejecuta. Para una sesión que ejecuta Mjolnir, ese es el directorio personal preparado de la sesión, no el
directorio personal de tu perfil, en esta máquina igual que en cualquier otro destino. Mjolnir incluye el
registro nativo en los puntos de control de la sesión y lo elimina con la sesión.

Esto significa que:

- El propio comando de reanudación de tu harness, como `codex resume` o
  `claude --resume`, no enumera las sesiones que ejecuta Mjolnir. Búscalas y reanúdalas
  mediante Mjolnir: las pestañas **Mjolnir** y **Archivadas** del
  cuadro de diálogo de sesiones (`prefix+g`), `mj resume` o `sessionwiki search`.
- La pestaña **Importación** y `mj import` leen los directorios personales de tus perfiles, así que solo enumeran
  las sesiones que ejecutaste fuera de Mjolnir.

## Conciliación de credenciales

El daemon concilia cada perfil con sus sesiones activas aproximadamente una vez por
minuto y puede iniciar una pasada inmediata tras un fallo de autenticación.
Cada sesión, incluida una en esta máquina, tiene su propia copia del inicio de sesión en
su directorio personal preparado. Normalmente, el directorio personal del perfil del lado del controlador es el canónico y
reemplaza las copias más antiguas de las sesiones. Si un inicio de sesión rotativo pasa a ser más reciente dentro de una
sesión, esa copia puede convertirse en la canónica y propagarse después a las sesiones hermanas.
Por tanto, varias sesiones de un mismo perfil tienen copias de una misma concesión rotativa,
igual que las sesiones de contenedor.

Los inicios de sesión de Codex, Kimi Code y Muse Code se renuevan antes de que caduquen cuando
es posible. Para Claude, es preferible el token de configuración de larga duración descrito antes. Un
fallo de conciliación se muestra en lugar de descartarse en silencio.

La autenticación de GitHub es independiente de la autenticación de los harness. Mjolnir lee
`GH_TOKEN`, luego `GITHUB_TOKEN` y luego `gh auth token --hostname github.com`.
Envía el token activo a cada sesión activa no local, incluidas las SSH sin aislamiento, para que
Git por HTTPS y `gh` funcionen sin copiar las claves SSH. Se excluye localhost sin aislamiento.
El token de GitHub también se excluye de los puntos de control y de los archivos.

## Sincronización de skills

Todos los harness compatibles excepto DSH resuelven las skills gestionadas por Mjolnir desde
`skills/` dentro del directorio personal de su perfil. Mjolnir trata la copia del controlador como
la de referencia y la envía a las sesiones activas en el mismo ciclo de conciliación.
Esta dirección es deliberada: una sesión no puede sobrescribir el árbol de skills canónico
de tu máquina. DSH puede cargar skills desde sus propios árboles `.agents/skills`,
pero Mjolnir todavía no los gestiona.

Claude Code y Codex también tienen skills propias en `skills/`. Claude
Code aprovisiona `skills/synced/` desde tu cuenta de claude.ai y mueve las skills que
elimina a `skills/.trash/`. Codex escribe sus skills integradas en
`skills/.system/`. Estos directorios pertenecen al harness, que los escribe
en el directorio personal desde el que se ejecute, incluido el de una sesión. Mjolnir no los
prepara, no los compara ni los envía, y nunca los reemplaza ni los elimina en una
sesión.

La sincronización lee el `skills/` del lado del controlador del mismo modo en que lo copia la preparación del lanzamiento.
Sigue los enlaces simbólicos, omite un enlace cuyo destino falta y lee una sola vez
un directorio que enlaza de vuelta a sí mismo, así que una skill enlazada forma parte tanto del
árbol preparado como del sincronizado. Solo escribe en el directorio personal preparado de la sesión,
nunca en tu propio directorio `skills/`.

Todo el árbol viaja como un único archivo comprimido con gzip, codificado en base64, en una
sola trama de retransmisión de 8 MiB. Los límites de tamaño se aplican a los tamaños comprimidos:

- **1 MiB por archivo, comprimido** (`MAX_SKILLS_FILE_BYTES`). Mjolnir mide un
  archivo comprimiéndolo por separado; un archivo de 1 MiB o menos siempre cabe. Un
  archivo mayor que siga superando 1 MiB una vez comprimido, o un archivo que no se puede
  leer, queda fuera de la sincronización, y el resto del árbol se sigue sincronizando. El
  daemon y el worker de cada sesión registran una advertencia la primera vez que omiten un
  archivo, con el archivo en su campo `path`: `skills file is <size> bytes and
  compresses to <compressed> bytes, above the 1048576 byte limit; leaving it
  out of skills sync`. Las omisiones posteriores solo se registran en el nivel de depuración. La
  preparación del lanzamiento no tiene límite de tamaño por archivo, así que una sesión nueva empieza con el archivo; el
  siguiente envío de un árbol modificado lo quita de la sesión.
- **4 MiB por árbol, comprimido** (`MAX_SKILLS_ARCHIVE_BYTES`), contando el contenido
  de los archivos, las rutas y unos pocos bytes por archivo. Base64 convierte 4 MiB en unos 5,3 MiB,
  lo que deja espacio en la trama para el resto del mensaje.
- **64 MiB por árbol, sin comprimir** (`MAX_SKILLS_TREE_BYTES`). Este límite
  evita que un archivo pequeño se expanda hasta ocupar más memoria de la que debería
  usar un worker. Las skills reales alcanzan el límite comprimido mucho antes. Un solo archivo
  mayor que esto queda fuera sin leerse.
- **1024 archivos por árbol** (`MAX_SKILLS_FILES`).

En la práctica, el texto se comprime bien, así que caben skills con varios megabytes de
Markdown, HTML o scripts. Por ejemplo, una página de demostración HTML de 2,2 MB se comprime
hasta unos 300 KB. Un binario incluido en el repositorio, como una imagen, un archivo comprimido o un archivo
de modelo, apenas se comprime, así que uno de más de 1 MiB sigue quedando fuera.

Los directorios que un harness mantiene para sí mismo no cuentan para estos límites. Un
árbol que supera cualquiera de los límites de tamaño por árbol, o que tiene más de 1024 archivos, no se
recorta: la conciliación falla para todas las sesiones de ese perfil, incluida la sincronización
de credenciales, hasta que el árbol vuelve a estar dentro de los límites.

Una sesión cuyo worker procede de una versión anterior a los archivos comprimidos (protocolo
de retransmisión 23) solo lee el formato sin comprimir. Hasta que ese worker se reemplace
en el siguiente momento sin actividad de la sesión después de la actualización, Mjolnir le envía el árbol
sin comprimir, con los límites contando los tamaños brutos: 1 MiB por archivo y 4 MiB por
árbol. Un archivo de más de 1 MiB queda fuera de esa sesión, y la advertencia del daemon
indica que está `above the 1048576 byte limit of an uncompressed skills archive`.

### Skills gestionadas

Mjolnir instala la skill `mj` en las sesiones en localhost. Puedes pedir al modelo
que «configure mj con ...»; la skill explica cómo editar tu configuración de Mjolnir
e incluye la [referencia de configuración](/es/configuration/).
También enseña la orquestación de sesiones mediante la CLI `mj`. Los agentes en localhost
reciben las rutas de configuración y de datos del daemon propietario para que sus comandos
se dirijan a la misma instancia de Mjolnir.

Las sesiones de contenedor, SSH y EC2 no reciben esta skill de la CLI del host. Sus
herramientas MCP de delegación y de historial de sesiones llevan sus propias instrucciones. Tanto la preparación
del lanzamiento como la conciliación continua de skills aplican esta distinción,
incluida la eliminación de una copia antigua de una sesión aislada. El directorio `skills/mj/`
está reservado: las sesiones en localhost reciben la copia gestionada y las sesiones aisladas
la omiten, aunque el perfil contenga una copia del usuario. Tu propio directorio `skills/`
no se toca.

El recuerdo de sesiones lo proporciona el servidor MCP `mj-memory`:
`search_history` y `read_session`. Consultan el índice de sesiones
del controlador en los destinos locales, de contenedor y SSH sin instalar `sw` ni
copiar el índice al destino. `read_session` devuelve con cada página el título de la sesión,
la herramienta, el proyecto, las horas de inicio y fin y el número de mensajes. Lee
hacia atrás con `tail` o `before`, filtra con `role="dialogue"` (turnos del usuario y del asistente
sin resúmenes de herramientas; `search_history` también lo acepta), recorre por encima las transcripciones
largas con `max_message_chars` y acepta `"self"` para la sesión
que hace la llamada. El `"self"` de un subagente indica su sesión padre y su directorio de informes,
porque las transcripciones de los subagentes no se indexan. Claude recibe estas herramientas de historial y conserva
las notas nativas del proyecto. Los demás harness leen y escriben la réplica de la memoria del proyecto
de su sesión con sus propias herramientas de archivos. Las herramientas de historial aplicables se
vuelven a registrar cuando se reanuda una sesión.

Las lecturas del historial están acotadas e incluyen información para continuar. El índice puede
ir por detrás de las sesiones activas, y a las transcripciones más antiguas les pueden faltar marcas de tiempo o la salida de las herramientas.
Las consultas requieren un controlador conectado y agotan su tiempo de espera a los 60 segundos. Los archivos
locales de la memoria del proyecto siguen siendo utilizables mientras espera una consulta del historial. Las herramientas de historial
nunca reanudan ni restauran sesiones antiguas.
Las skills `recall` y `provenance` que aporte el usuario se conservan.

El árbol de destino se reemplaza de forma atómica. Por tanto, eliminar el directorio `skills/`
del lado del controlador elimina el árbol sincronizado en la siguiente conciliación
correcta. Otros directorios de la lista de permitidos, como los plugins de los harness, se
preparan cuando se crea una sesión, pero no forman parte de esta sincronización continua
de skills.

## Entornos de ejecución de los harness

Mjolnir se comunica con los harness mediante el Agent Client Protocol (ACP). La
imagen de agente publicada ya incluye la pila de puentes compatible. Los destinos
de contenedor usan ese entorno de ejecución proporcionado por el destino.

Los workers bare locales, SSH sin aislamiento y EC2, en cambio, instalan las versiones exactas fijadas por la
versión de Mjolnir en `$XDG_CACHE_HOME/mjolnir/harnesses`, o en
`$HOME/.cache/mjolnir/harnesses` cuando `XDG_CACHE_HOME` no está definida. Solo lanzan
la ruta absoluta resultante, nunca un ejecutable compatible arbitrario del
`PATH`. DSH es la excepción y nunca se instala; consulta más abajo.

Para Codex, Claude y Muse, Mjolnir usa Node.js 22 o posterior con npm y npx
cuando el `PATH` de la sesión ya proporciona esa pila. La alternativa con npx de DSH necesita
Node.js 24.9 o posterior. Si no, Mjolnir descarga la distribución fijada de Node.js 24.22.1
con su cliente HTTPS interno, verifica su suma de comprobación SHA-256
publicada y la instala en `$XDG_CACHE_HOME/mjolnir/node` (o en
`$HOME/.cache/mjolnir/node`). El directorio `bin` gestionado se antepone para el
harness y sus procesos hijos. Un destino que replica la distribución de Node.js
puede establecer `NODEJS_ORG_MIRROR` (o la compatible `NVM_NODEJS_ORG_MIRROR`) en una
URL base HTTPS; Mjolnir sigue comprobando el resumen criptográfico fijado.

Kimi Code y Grok Build se instalan a partir de sus artefactos de versión directos por plataforma,
con sumas de comprobación SHA-256 fijadas. Mjolnir lanza el adaptador
`muse-acp` fijado mediante npx y descarga el binario nativo de Muse fijado,
verificando su suma de comprobación SHA-256. Se admiten Linux y macOS, en x86-64 y ARM64.
El binario nativo de Muse conserva sus propias condiciones originales.
OpenCode descarga de npm el paquete de OpenCode 2 fijado para la plataforma
(`@opencode/cli-<platform>`), el mismo paquete que obtiene el propio instalador de OpenCode,
y lo verifica dentro del proceso. Se admiten Linux y macOS, en x86-64 y ARM64.
La instalación fijada desactiva la actualización automática de OpenCode para que una sesión en ejecución
nunca reemplace su propio binario.
Mjolnir gestiona `@brokkai/dsh-acp@0.8.2` en su caché de harness y lo incluye en
las imágenes de sesión. Se puede reutilizar un `dsh-acp` compatible que ya esté en el `PATH` del destino;
si no, Mjolnir instala el paquete fijado. Necesita Node.js 24.9 o
posterior. Mjolnir reutiliza un Node.js del sistema compatible o proporciona su Node.js gestionado
24.22.1 cuando hace falta. El paquete de npm incluye el puente nativo y el entorno de ejecución
de DSH fijado. Se admiten Linux y macOS, en x86-64 y ARM64. Linux necesita glibc
2.34 o posterior, así que las distribuciones musl como Alpine no pueden ejecutarlo.
Mjolnir informa de un requisito previo que falta y deja intacto el worker existente; no
invoca sudo ni un gestor de paquetes del sistema.

Las instalaciones se direccionan por contenido y se comparten entre las sesiones del mismo usuario
remoto. Un acierto de caché solo realiza comprobaciones locales del manifiesto y del ejecutable. Las actualizaciones
preparan una versión nueva antes de reemplazar un worker sin actividad. Las versiones antiguas siguen
reservadas durante toda la vida del proceso ACP, incluidos los turnos ocupados que duran
horas, y solo se eliminan cuando termina el último usuario. Para las imágenes de
contenedor personalizadas, consulta [Imágenes personalizadas](/es/custom-images/).

## Panel Perfiles

El tablero pide a cada perfil configurado su capacidad actual y actualiza los
perfiles de forma independiente, para que un proveedor lento no retrase a los demás. Pulsa
`prefix+shift+r` para actualizar Destinos y Perfiles de inmediato.

El título del panel, `Profiles ▾`, abre un pequeño menú. Haz clic en él, o pulsa `.`
mientras el panel tiene el foco. **Actualizar** ejecuta la misma actualización que
`prefix+shift+r`, y **Configuración…** abre la página Perfiles de agente de Configuración.

| Harness | Origen de la cuota que muestra Mjolnir |
| --- | --- |
| Codex | Ventanas de uso y horas de restablecimiento del proveedor. Para un proveedor personalizado, las propias ventanas del proveedor cuando las publica. |
| Claude Code | Ventanas de suscripción de cinco horas y semanales, cuando se informan. |
| Kimi Code | Ventanas de uso que devuelve el servicio de Kimi configurado. |
| Grok Build | La extensión de facturación ACP del harness. |
| Muse Code | Ventanas de uso de la suscripción nativa y horas de restablecimiento, cuando se informan. El daemon renueva él mismo el inicio de sesión de Muse, así que la lectura no depende de que Muse se haya ejecutado. |
| OpenCode | No hay un endpoint de cuota publicado; el perfil muestra una lectura no disponible. |
| DSH | No hay endpoint de cuota; DeepSeek factura por uso, así que el perfil muestra `API`. |

`mj quota` muestra las mismas lecturas en el shell (`--refresh` vuelve a sondear; `--json` para scripts). Cuando una sesión se detiene porque su perfil se quedó sin cuota, Mjolnir calcula la hora de restablecimiento y reanuda entonces la sesión, salvo que Jev esté desactivado ([Sesiones](/es/sessions/)). También puedes trasladar la sesión a otro perfil al que le quede cuota.

Un perfil de Codex con un proveedor que no publica ningún endpoint de cuota, y un perfil
de DSH, muestran `API` en lugar de una ventana, porque tienen precio por uso. Una
lectura no disponible se muestra como un error para ese perfil; no hace que el perfil
desaparezca. La cuota es orientativa y no un planificador de control de admisión. La creación de sesiones sigue siendo decisión tuya.

Mjolnir puede usar un perfil que no sea de Claude y esté disponible en ese momento para el trabajo
auxiliar interno, como la compactación de transcripciones, cuando corresponda. No traslada en silencio
la sesión de código principal a otro perfil.

## Adaptadores de Muse

Muse Code puede ejecutarse a través de cualquiera de los dos adaptadores ACP, así que ambos se pueden comparar con
la misma cuenta y en la misma máquina:

```toml
[profiles.muse-bridge]
kind = "muse"
home = "/home/me/.config/muse"

[profiles.muse-native]
kind = "muse-native"
home = "/home/me/.config/muse"
```

Ambos tipos leen los mismos `auth.json`, `settings.json`, `trust.json`,
`AGENTS.md`, skills e historial de sesiones de `.data/muse`, así que los mismos archivos de sesión
nativos están disponibles para cualquiera de los dos perfiles. La detección automática solo agrega
el perfil `muse`, porque ambos tipos ejecutan el mismo ejecutable `muse`. Agrega un
perfil `muse-native` explícitamente.

Una sesión `muse-native` inicia `muse acp --trust-workspace`, para que se carguen el `AGENTS.md`
y las reglas del proyecto. Mjolnir escribe sus propias instrucciones de sesión en
el `AGENTS.md` del directorio personal preparado, que Muse lee como reglas del usuario. En un destino que
conserva las aprobaciones configuradas, la sesión usa el propio modo y el propio juez de aprobaciones de Muse.
En un destino aislado, Mjolnir selecciona el modo `allowAll` e inicia
el host con `--disable-sandbox`, así que no queda ninguna aprobación ni sandbox; este
adaptador acepta raíces adicionales del espacio de trabajo a través de ACP.

## Limitaciones de los harness

Muse admite chat y herramientas en streaming, imágenes, selectores de modelo y de esfuerzo,
preguntas de aprobación, cancelación y reanudación nativa. `/plan` e `/implement`
alternan el modo Plan de muse-acp, que traslada la sesión a un host de Muse que no puede
escribir archivos ni ejecutar comandos de shell; la aprobación del plan llega como texto del chat en lugar
de como un cuadro de diálogo de elección.

Muse decide el perfil de permisos de una sesión a partir de su archivo de configuración, así que
Mjolnir lo escribe en la configuración de Muse preparada. Con aprobaciones del guardián,
prepara `:ask-me`, mantiene activado el sandbox de Muse (quitando `--disable-sandbox` de los
`MUSE_SERVE_ARGS` de un perfil), selecciona las aprobaciones `promptUnmatched`
y activa la revisión automática de muse-acp para todas las sesiones: un segundo modelo
de Muse de solo lectura revisa cada solicitud de aprobación con una política de seguridad
al estilo de Codex, y una revisión fallida o inutilizable deniega la acción. El propio perfil
`:auto-review` de Muse nunca se prepara, porque `muse serve` lo rechaza.
Las sesiones sin restricciones también preparan `:ask-me`, pero seleccionan las aprobaciones `allowAll`
con la revisión automática desactivada y desactivan solo el sandbox
(`--disable-sandbox`), así que se ejecutan sin comprobaciones de permisos, como OpenCode.

El adaptador `muse` acepta una raíz de espacio de trabajo, sin directorios adjuntos.
`muse-native` acepta raíces adicionales del espacio de trabajo a través de ACP. La importación nativa y
la restauración de puntos de control pueden reubicar el espacio de trabajo de Muse conservando la identidad
de la sesión. Los archivos incluyen la sesión seleccionada y sus flujos hijos, no
otras sesiones ni credenciales. Las sesiones de Muse externas suelen venir de
`~/.local/share/muse/sessions` (`XDG_DATA_HOME/muse/sessions` cuando está definida); mj
las restaura en el directorio de datos aislado del perfil de destino.

Muse sin restricciones lee y escribe directamente los archivos de memoria del proyecto de su sesión
porque su sandbox está desactivado; con aprobaciones del guardián, las escrituras
fuera del espacio de trabajo pasan a la revisión automática. Recibe las herramientas MCP de historial de sesiones y de revisión de Mjolnir
mediante muse-acp 0.8.0 o posterior con Muse Code 1.3.0 o posterior. Mjolnir
prepara estas herramientas bajo demanda en los destinos gestionados y en los contenedores del daemon.
Una sesión cuyo entorno de ejecución de Muse no acepta servidores MCP, como una en un
contenedor creado a partir de una imagen antigua, continúa sin esas herramientas y lo
indica; suspéndela y reanúdala cuando la imagen se haya actualizado. Un revisor de Muse necesita sus herramientas MCP de revisión, así que no se inicia
sin ellas. Muse Spark también puede proporcionar inferencia auxiliar para los traspasos
entre harness; consulta
[Durabilidad y recuperación](/es/durability/).

- Kimi Code, OpenCode y DSH no tienen un modo de aprobación del guardián propio;
  en los destinos sin aislamiento, el [guardián de Mjolnir](/es/security/#el-guardián-de-mjolnir)
  revisa sus solicitudes de herramientas. No es un sandbox, así que es preferible un
  [destino de contenedor](/es/containers/) aislado o EC2 para el trabajo que no sea de confianza.
- OpenCode se comunica con los proveedores de terceros a través de su propia pasarela, así que
  no publica ningún endpoint de cuota y su perfil muestra la cuota como no disponible.
  Lee las reglas de permisos de `opencode.json`; con aprobaciones configuradas, también se aplica el
  hook del guardián de Mjolnir. Mjolnir indexa e importa sesiones
  de la base de datos SQLite de OpenCode; una sesión JSON heredada solo se puede importar
  después de que OpenCode la migre a SQLite. OpenCode nunca atiende la
  delegación ni la inferencia auxiliar de Mjolnir.
- DSH no tiene sandbox: los comandos se ejecutan directamente en el host, y solo sus herramientas
  de archivos están limitadas a las raíces del espacio de trabajo. Con aprobaciones configuradas,
  Mjolnir selecciona el `permission_mode` `ask` de dsh-acp en cada apertura de sesión, así que
  cada escritura, comando y llamada a herramienta MCP pide permiso, excepto las llamadas a las
  propias herramientas `mj-agents` y `mj-memory` de Mjolnir, que el worker aprueba
  sin preguntar, como hacen las sesiones de Claude y Codex; una política sin restricciones
  selecciona `allow`. El interruptor Plan cambia dsh-acp a su modo
  `plan` y lo devuelve a su modo `agent`. DSH acepta varias raíces del espacio
  de trabajo y directorios adjuntos. Los puntos de control conservan el
  `sessions/<id>.json` de la sesión, y una restauración en otra ruta del espacio de trabajo reescribe
  el directorio de trabajo del registro para que la sesión se reanude. Los historiales nativos de DSH
  y los registros de sesión de dsh-acp se pueden buscar, y los registros de dsh-acp se pueden
  importar. Los registros del almacén de la CLI de DSH no se pueden importar. Una sesión de DSH puede usar
  los subagentes de Mjolnir, y un perfil de DSH puede ejecutarlos: lee la política de delegación
  de su `AGENTS.md` preparado y recibe las herramientas `mj-agents` a través de ACP.
  DSH también tiene subagentes propios, así que se ofrece Nativos. Mjolnir prepara un
  parche del directorio personal de DSH que omite los plugins de delegación nativos de DSH salvo que la sesión
  mantenga Nativos, para que una hija de Mjolnir no pueda confundirse con el agente raíz de DSH.
  Proporciona inferencia auxiliar de la familia DeepSeek
  con su modelo flash solo cuando su URL base es el propio
  `api.deepseek.com` de DeepSeek y su clave está definida.
- Un puente personalizado debe hablar la versión y las funciones de ACP que espera Mjolnir.
- El directorio personal de un perfil está ligado a una cuenta. No apuntes dos perfiles al mismo directorio personal
  esperando que representen cuentas distintas.
- El `environment` del perfil se guarda como texto sin formato en `config.toml`; no lo uses
  como almacén general de secretos.

Continúa con [Ciclo de vida de las sesiones](/es/sessions/) para ver cómo interactúan el perfil, el modelo, el esfuerzo,
el modo plan y las elecciones de reanudación.
