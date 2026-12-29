---
title: Entornos de proyecto
description: Declarar las herramientas de un repositorio con mise y compilar imágenes a partir de esa receta con mj image build.
sourceHash: "5cad1238ec91"
---

Un repositorio indica qué herramientas necesitan sus sesiones con [mise](https://mise.jdx.dev/),
un gestor de versiones de herramientas. Las sesiones en contenedores instalan esas
herramientas después del clon, en segundo plano mientras se inicia el agente. Para
inicios más rápidos, `mj image build` compila una imagen a partir de la misma receta
y la registra para el proyecto.

## Declarar las herramientas

mise lee `mise.toml` en la raíz del repositorio:

```toml
[tools]
node = "24"
python = "3.13"
"cargo:cargo-nextest" = "0.9.143"

[bootstrap.packages]
# System packages, installed with the image's package manager.
"apt:libssl-dev" = "latest"
"apt:pkg-config" = "latest"
```

También lee los archivos de versión que muchos repositorios ya tienen:
`rust-toolchain.toml` (o `rust-toolchain`), `.nvmrc`, `.node-version`,
`.python-version`, `.ruby-version`, `.go-version` y `.tool-versions`. Un
repositorio que solo tiene esos archivos no necesita `mise.toml`. Un `mise.lock` junto a
la receta fija las URL de descarga y las sumas de comprobación.

## Qué ocurre cuando se inicia una sesión

En un destino de contenedor (Podman, Docker, Apple container, sus variantes por SSH y
Nitro), después de clonar cada repositorio el worker pregunta a mise qué le falta a cada
copia de trabajo que tiene una receta. Este es el breve paso «Instalar las herramientas
del proyecto» del inicio. El worker usa el propio `mise` de la imagen si lo tiene y,
si no, instala el mise fijado por Mjolnir y verificado con suma de comprobación. Las
herramientas instaladas están en el `PATH` del agente y de sus comandos a través del
directorio de shims de mise.

Si no falta nada, como en una imagen compilada a partir de la receta, no ocurre nada
más. mise no puede saber si se ha ejecutado un comando `[hooks] postinstall`, así que
una receta que tiene uno solo se considera satisfecha en una imagen compilada exactamente
a partir de esa receta. En caso contrario, el agente se inicia de inmediato y el worker
ejecuta, en segundo plano, en cada copia de trabajo que lo necesita:

    mise bootstrap packages apply --yes
    mise install

El agente recibe dos mensajes a través de su buzón, el mismo que transporta los
informes de los subagentes. El primero, que le espera cuando se inicia, lista lo que se
está instalando y advierte de que los comandos que necesitan esas herramientas pueden
esperar o fallar hasta el segundo. El segundo indica que la instalación terminó, o nombra
el comando que falla y el archivo de registro, `project-tools.log` en el directorio del
worker de la sesión, para que el agente pueda reparar la receta y volver a ejecutar
`mise install`. Un fallo también muestra un aviso en la sesión; la sesión en sí no se ve
afectada. Cerrar la sesión detiene la instalación.

Las sesiones locales de Windows y por SSH reciben las mismas raíces de copias de
trabajo que las sesiones en contenedor. El worker confía en cada copia de trabajo
del proyecto durante la sesión, comprueba qué falta y ejecuta `mise install`. Un
comando `[hooks] postinstall` se ejecuta con la cuenta de Windows en cada inicio
nuevo, también cuando las herramientas ya están instaladas. Las sesiones en
contenedor aplican además los paquetes del sistema de la receta.

Los paquetes del sistema necesitan root, que las sesiones de Podman tienen; en Docker y
Apple container el usuario de la imagen necesita root o `sudo` sin contraseña. Las
sesiones en destinos bare POSIX omiten este paso.

La instalación se ejecuta en cada contenedor nuevo, así que la descarga en frío de la
cadena de herramientas se repite en cada sesión. Rust y Node en la imagen predeterminada
tardan unos veinte segundos; las recetas grandes tardan minutos. Compila una imagen para
evitarlo.

## Compilar una imagen de proyecto

Indica un registro una sola vez, en `~/.config/mjolnir/config.toml`:

```toml
[images]
repository = "ghcr.io/your-org/mj-images"
```

Luego, desde dentro del repositorio:

    mj image build

mj compila en el host de un destino de contenedor (de forma predeterminada, el destino
de la sesión o el que tienes recordado) con el motor de contenedores de ese host. La base
es la imagen configurada del destino, fijada por digest, más mise y la receta. La
etiqueta es un hash de toda la entrada de la compilación, así que la misma receta sobre la
misma base y la misma plataforma siempre da la misma etiqueta; si esa etiqueta ya está en
el registro, mj la descarga en lugar de compilar. La imagen se publica en el registro y se
anota para el proyecto y la plataforma:

```toml
[images.bundles.my-project]
"linux/amd64" = "ghcr.io/your-org/mj-images/my-project:0123456789abcdef"
```

Las nuevas sesiones de ese proyecto en un destino de esa plataforma ejecutan la imagen
registrada en lugar de la imagen del destino. En ellas, el paso «Instalar las herramientas
del proyecto» encuentra todo instalado, y el agente no recibe ningún mensaje al respecto.
Elimina la entrada para volver a la imagen del destino.

Opciones: `--target` elige el destino cuya imagen sirve de base y cuyo host compila,
`--bundle` el proyecto para el que se registra, `--name` el nombre de la imagen (de forma
predeterminada, el id del proyecto), y `--print` imprime el Containerfile generado sin
compilar. Para Nitro, mj compila en un destino de contenedor configurado de la misma
plataforma e indica qué constructor eligió. Compila cada imagen de Nitro para la
arquitectura del host. Las sesiones se ejecutan como root dentro del invitado.

Las subidas y descargas usan el inicio de sesión en el registro del propio motor en ese
host. Si el registro se niega, el error muestra el comando de inicio de sesión que hay que
ejecutar allí, por ejemplo `podman login ghcr.io` o `ssh host podman login ghcr.io`. Nitro
descarga con crane como root en el host. Para un registro privado, ejecuta
`ssh host sudo crane auth login ghcr.io -u <user> --password-stdin`, sustituyendo el
host, el registro y las credenciales.

`mj ec2 create` precarga la imagen base y las imágenes de bundle asignadas a la plataforma
del nuevo host. El proceso de refresco periódico recupera las imágenes obsoletas en
Nitro después de que todas las descargas para ese host tengan éxito. Las imágenes que usan
los sandboxes conservados o los reemplazos de raíz preparados siguen disponibles.

`mj image status` indica, para cada plataforma registrada, si la imagen sigue coincidiendo
con la receta actual (`current` o `recipe changed`), o `unknown` cuando ningún destino
identifica la base. Pasa `--target` para resolverlo. Cuando un destino Nitro no tiene
ningún constructor disponible para la plataforma, el estado sigue listando sus
asignaciones con la vigencia `unknown (no builder for <platform>)`.

## Caché de compilación compartida en Nitro

Cada sandbox de Nitro mantiene su caché de compilación de mbx dentro de su VM. Usa un
remoto S3 para reutilizar las salidas de compilación de Rust y C/C++ que publica la CI:

```sh
mj ec2 create c8id.4xlarge --zone us-east-1a --runtime nitro --cpus 4 --memory-gib 8 \
  --mbx-remote s3://your-build-cache/mbx
```

Mjolnir crea o reutiliza un perfil de instancia de EC2 de solo lectura y registra el
remoto en la configuración de la máquina. Usa `--mbx-remote-region` si el bucket está en
otra región. Si AWS deniega la configuración o la asociación del perfil, Mjolnir informa
de la denegación y crea el host con el remoto desactivado.

Para un host existente, asocia un perfil de instancia y establece las mismas claves en
`~/.config/mjolnir/config.toml`:

```sh
aws ec2 associate-iam-instance-profile --instance-id i-0123456789abcdef0 \
  --iam-instance-profile Name=your-nitro-cache-reader
```

```toml
[machines.nitro-builder.build_cache]
remote = "s3://your-build-cache/mbx"
remote_region = "us-east-1" # Optional. Defaults to the Nitro host's region.
```

Un rol que asocias tú mismo necesita `s3:GetObject` para los objetos bajo el prefijo de la
caché y `s3:ListBucket` sin condiciones sobre el bucket de la caché. S3 puede informar de
un objeto que falta como AccessDenied cuando el rol no puede listar el bucket. El proxy de
Nitro nunca expone a los invitados el listado del bucket. Comprueba el acceso del host con
`mj doctor`. [Permisos de S3 GetObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObject.html)

El espacio de nombres es de forma predeterminada el `owner/repository` de GitHub tal como
está escrito en el ajuste `github` del bundle, incluidas sus mayúsculas y minúsculas.
Establece `mbx_namespace` en un repositorio del bundle para sustituirlo o para habilitar
un repositorio local sin origen en GitHub. Usa el mismo valor en la CI. Un sandbox puede
leer los espacios de nombres de todos los repositorios de su bundle. Su repositorio
principal proporciona el espacio de nombres predeterminado, o lo proporciona el primer
repositorio con espacio de nombres cuando el principal no tiene ninguno.

Solo una CI de confianza debe tener acceso de escritura. Quien escribe puede sobrescribir
resultados de compilación que usará otra sesión. Limita los permisos de S3 del rol de la
CI a su propio espacio de nombres de caché. El host lee S3 con su rol de instancia y sirve
al invitado a través de un proxy de solo lectura. mbx advierte del HTTP sin cifrar y sin
autenticar en el enlace entre invitado y host, porque el HTTP sin cifrar no protege el
tráfico contra la lectura o la modificación en tránsito. Usa el enlace privado de Nitro
para este endpoint.

El siguiente flujo de trabajo supone que tu configuración de CI ha instalado el `mbx`
fijado y la cadena de herramientas del proyecto. Sustituye `main` por tu rama
predeterminada protegida. Configura la plantilla de sujeto OIDC de GitHub con
`include_claim_keys: ["repo", "ref", "event_name"]`. La política de confianza de AWS
debe comparar la audiencia con `sts.amazonaws.com` y el sujeto con el valor exacto para el
repositorio, la rama y el evento push de confianza. Para un sujeto basado en nombres, usa
`repo:your-org/your-repo:ref:refs/heads/main:event_name:push`.
Incluye los ID del propietario y del repositorio si tu repositorio usa sujetos
inmutables. Así se limita el alcance de las credenciales de AWS aunque alguien cambie el
desencadenador del flujo de trabajo. [Personalización del sujeto OIDC de GitHub](https://docs.github.com/en/actions/reference/security/oidc#customizing-the-subject-claims-for-an-organization-or-repository)

```yaml
on:
  push:
    branches: [main]

jobs:
  seed-build-cache:
    if: github.event_name == 'push' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch) && github.ref_protected
    runs-on: ubuntu-latest
    permissions:
      contents: read
      id-token: write
    env:
      MBX_REMOTE_URL: s3://your-build-cache/mbx
      MBX_REMOTE_NAMESPACE: ${{ github.repository }}
      MBX_REMOTE_S3_REGION: us-east-1
    steps:
      - uses: actions/checkout@v6
        with:
          persist-credentials: false
      # Install the pinned mbx and build toolchain here.
      - uses: aws-actions/configure-aws-credentials@v6.3.0
        with:
          role-to-assume: arn:aws:iam::123456789012:role/your-mbx-ci-writer
          aws-region: us-east-1
      - run: mbx build --locked
```

## Límites

mise cubre las cadenas de herramientas de lenguajes, las herramientas de línea de
comandos y los paquetes del sistema. Lo que no puede expresar corresponde a una imagen
personalizada: compílala como prefieras y establece la `image` del destino. mj sigue
aportando allí su worker y los puentes de los harness, y sigue ejecutando encima el paso
de herramientas del proyecto. Consulta [Imágenes personalizadas](/es/custom-images/).
