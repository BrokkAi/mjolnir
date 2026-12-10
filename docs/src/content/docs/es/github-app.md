---
title: Credenciales de la GitHub App
description: Configurar tokens de instalación de una GitHub App gestionados por el controlador para las sesiones de Mjolnir y la CI.
sourceHash: "2028723da505"
---

Mjolnir puede emitir tokens de instalación de una GitHub App para los
repositorios de un bundle. La clave privada se queda en el host controlador de
Mjolnir, y el controlador comparte un token en caché entre el aprovisionamiento,
la reanudación, la sincronización de credenciales de las sesiones en ejecución y
el comando `mj github-token`.

## Crear e instalar la App

1. En GitHub, crea una GitHub App privada en tu cuenta o en tu organización.
   Consulta las guías de GitHub para [registrar una App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app)
   y [elegir los permisos](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/choosing-permissions-for-a-github-app).
2. Concede en el repositorio **Contents: Read and write** y **Metadata: Read-only**.
   Agrega **Workflows: Read and write** solo si las sesiones deben hacer push de
   cambios en archivos de `.github/workflows`.
3. Instala la App en cada organización o cuenta de usuario a cuyos repositorios
   deba acceder Mjolnir. Limita la instalación a los repositorios necesarios.
4. Crea una clave privada para la App y copia su archivo PEM al host
   controlador. Restringe el archivo al usuario del daemon, por ejemplo con
   `chmod 600`.
5. Anota el ID de la App y, opcionalmente, el ID de cada instalación desde la
   página de configuración de la instalación de la App.

## Configurar Mjolnir

Agrega esto al `config.toml` del controlador:

```toml
[github.app]
app_id = 1234
private_key_path = "/home/mj/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

El mapa de instalaciones es opcional. Cuando falta un propietario, Mjolnir
pregunta a GitHub por la instalación del repositorio o de la cuenta y guarda el
resultado en caché. La ruta de la clave debe poder leerse en el host
controlador. Reinicia el daemon después de cambiar la configuración de la App.

Los subconjuntos de permisos son opcionales. Cada tabla es una concesión
completa para su tipo de token: enumera todos los permisos que debe recibir el
token. Los nombres de los permisos usan las claves de permisos de GitHub y los
valores son `"read"` o `"write"`. Por ejemplo, las sesiones pueden usar los
permisos indicados con los estados en solo lectura, mientras que los tokens de
`mj github-token` reciben acceso de escritura a los estados:

```toml
[github.app.session_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "read"
metadata = "read"

[github.app.token_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "write"
metadata = "read"
```

Agrega a ambas tablas cualquier otra clave de permiso que necesite tu GitHub
App. Cuando se omite una tabla, Mjolnir no envía ningún campo `permissions` y
GitHub aplica la concesión completa de la instalación. Mjolnir compara los
niveles configurados con la instalación y se niega a emitir un token si la
concesión es demasiado limitada. La restricción a repositorios y los
subconjuntos de permisos se aplican conjuntamente.

Un `[github] session_token_path = "~/.secrets/gh_agents_pat"` opcional reemplaza
los tokens de la App entregados a las sesiones por un PAT dedicado. Se aplica a
todos los destinos al iniciar, reiniciar, reanudar y en la sincronización de
credenciales habitual. El archivo se lee en el host del daemon; un archivo que
falta o no es válido informa de un error sin recurrir a una alternativa. Esto no
cambia los tokens de la App que devuelve `mj github-token`.
Consulta [Configuración](/es/configuration/#token-de-github-de-las-sesiones-github).

Sin este reemplazo ni `[github.app]`, Mjolnir sigue usando `GH_TOKEN`, `GITHUB_TOKEN` o
`gh auth token`. La clave privada y los tokens de instalación no se guardan en la
base de datos ni en los puntos de control de las sesiones.

## Alcance de los tokens y límite por sesión

Cada sesión puede usar repositorios de una sola instalación de la GitHub App. La
creación de una sesión informa de un error cuando su bundle necesita más de una
instalación. Los tokens de sesión se limitan a los repositorios de ese bundle;
el controlador mantiene una entrada de caché separada para cada instalación y
cada conjunto ordenado de repositorios. Los tokens se renuevan cuando les quedan
menos de 10 minutos de validez. Las sesiones locales, remotas y en contenedor en
ejecución reciben el token renovado a través de la sincronización de
credenciales.

Usa la caché compartida del daemon para obtener un token para la CI o la
automatización del lado del host:

```sh
export GH_TOKEN="$(mj github-token --owner acme)"
gh api /user
```

`--owner` devuelve un token válido para toda la instalación. Usa `--repo` para
restringir un token al repositorio seleccionado, o repítelo para seleccionar
varios repositorios de la misma instalación:

```sh
export GH_TOKEN="$(mj github-token --repo acme/project)"
export GH_TOKEN="$(mj github-token --repo acme/project --repo acme/tools)"
```

El comando rechaza los conjuntos de repositorios que abarcan varias
instalaciones.

El comando requiere un daemon en ejecución y una App configurada. Su salida es
una credencial: mantenla fuera de los registros y descártala cuando termine el
trabajo.
