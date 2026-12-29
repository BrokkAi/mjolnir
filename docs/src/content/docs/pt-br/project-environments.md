---
title: Ambientes de projeto
description: Declarar as ferramentas de um repositório com o mise e criar imagens a partir dessa receita com mj image build.
sourceHash: "5cad1238ec91"
---

Um repositório informa de quais ferramentas as sessões dele precisam com o
[mise](https://mise.jdx.dev/), um gerenciador de versões de ferramentas. As
sessões em contêiner instalam essas ferramentas depois do clone, em segundo
plano, enquanto o agente inicia. Para inícios mais rápidos,
`mj image build` cria uma imagem a partir da mesma receita e a registra para o
projeto.

## Declarar as ferramentas

O mise lê o `mise.toml` na raiz do repositório:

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

Ele também lê os arquivos de versão que muitos repositórios já têm:
`rust-toolchain.toml` (ou `rust-toolchain`), `.nvmrc`, `.node-version`,
`.python-version`, `.ruby-version`, `.go-version` e `.tool-versions`. Um
repositório que só tem esses arquivos não precisa de `mise.toml`. Um `mise.lock`
ao lado da receita fixa as URLs de download e as somas de verificação.

## O que acontece quando uma sessão inicia

Em um destino de contêiner (Podman, Docker, Apple container, as formas SSH deles e
Nitro), depois de clonar cada repositório, o worker pergunta ao mise o que falta
em cada cópia de trabalho que tem uma receita. Essa é a etapa curta “Instalar
ferramentas do projeto” da inicialização. O worker usa o `mise` da própria imagem,
se ela tiver um; caso contrário, instala o mise fixado pelo Mjolnir, verificado por
soma de verificação. As ferramentas instaladas ficam no `PATH` do agente e dos
comandos dele por meio do diretório de shims do mise.

Se nada estiver faltando, como em uma imagem criada a partir da receita, nada mais
acontece. O mise não consegue dizer se um comando `[hooks] postinstall` foi
executado, portanto uma receita que tenha um só é considerada satisfeita em uma
imagem criada exatamente a partir dessa receita. Caso contrário, o agente inicia
imediatamente e o worker executa, em segundo plano, em cada cópia de trabalho que
precisa:

    mise bootstrap packages apply --yes
    mise install

O agente recebe duas mensagens pela caixa de correio dele, a mesma que traz os
relatórios dos subagentes. A primeira, que o aguarda quando ele inicia, lista o
que está sendo instalado e avisa que os comandos que precisam dessas ferramentas
podem esperar ou falhar até a segunda. A segunda diz que a instalação terminou ou
nomeia o comando que falhou e o arquivo de log, `project-tools.log` no diretório
do worker da sessão, para que o agente possa corrigir a receita e executar
`mise install` novamente. Uma falha também mostra um aviso na sessão; a sessão em
si não é afetada. Encerrar a sessão interrompe a instalação.

As sessões locais do Windows e por SSH recebem as mesmas raízes de cópias de
trabalho das sessões em contêiner. O worker confia em cada cópia de trabalho do
projeto durante a sessão, verifica o que falta e executa `mise install`. Um
comando `[hooks] postinstall` é executado na conta do Windows em cada início
novo, mesmo quando as ferramentas já estão instaladas. As sessões em contêiner
aplicam ainda os pacotes do sistema da receita.

Os pacotes do sistema precisam de root, que as sessões do Podman têm; no Docker e
no Apple container, o usuário da imagem precisa ser root ou ter `sudo` sem senha.
As sessões em destinos bare POSIX omitem essa etapa.

A instalação é executada em cada novo contêiner, portanto o download de uma
toolchain sem cache se repete a cada sessão. Rust e Node na imagem padrão levam
cerca de vinte segundos; receitas grandes levam minutos. Crie uma imagem para
evitar isso.

## Criar uma imagem de projeto

Indique um registro uma única vez, em `~/.config/mjolnir/config.toml`:

```toml
[images]
repository = "ghcr.io/your-org/mj-images"
```

Depois, de dentro do repositório:

    mj image build

O mj cria a imagem no host de um destino de contêiner (por padrão, o destino da
sessão ou o destino memorizado) com o mecanismo de contêineres desse host. A base
é a imagem configurada do destino, fixada por digest, mais o mise e a receita. A
tag é um hash de toda a entrada da criação, portanto a mesma receita sobre a mesma
base e a mesma plataforma sempre gera a mesma tag; se essa tag já estiver no
registro, o mj a baixa em vez de criá-la. A imagem é enviada ao registro e gravada
para o projeto e a plataforma:

```toml
[images.bundles.my-project]
"linux/amd64" = "ghcr.io/your-org/mj-images/my-project:0123456789abcdef"
```

As novas sessões desse projeto em um destino dessa plataforma executam a imagem
gravada em vez da imagem do destino. Nelas, a etapa “Instalar ferramentas do
projeto” encontra tudo instalado, e o agente não recebe mensagens sobre isso. Exclua
a entrada para voltar à imagem do destino.

Opções: `--target` escolhe o destino cuja imagem é a base e cujo host faz a
criação, `--bundle` o projeto para o qual ela é gravada, `--name` o nome da imagem
(padrão: o id do projeto), e `--print` imprime o Containerfile gerado sem criar a
imagem. Para o Nitro, o mj cria a imagem em um destino de contêiner configurado
para a mesma plataforma e informa qual construtor escolheu. Crie cada imagem do
Nitro para a arquitetura do host. As sessões são executadas como root dentro do
convidado.

O push e o pull usam o login no registro do próprio mecanismo nesse host. Se o
registro recusar, o erro mostra o comando de login a executar lá, por exemplo
`podman login ghcr.io` ou `ssh host podman login ghcr.io`. O Nitro faz o pull com
o crane como root no host. Para um registro privado, execute
`ssh host sudo crane auth login ghcr.io -u <user> --password-stdin`, substituindo o
host, o registro e as credenciais.

`mj ec2 create` pré-carrega a imagem base e as imagens de bundle atribuídas à
plataforma do novo host. O verificador periódico de atualização recupera o espaço
das imagens obsoletas no Nitro depois que todos os pulls desse host são
bem-sucedidos. As imagens em uso por sandboxes retidos ou por substituições de
raiz preparadas continuam disponíveis.

`mj image status` informa, para cada plataforma gravada, se a imagem ainda
corresponde à receita atual (`current` ou `recipe changed`), ou `unknown` quando
nenhum destino identifica a base. Passe `--target` para resolvê-la. Quando um
destino Nitro não tem construtor disponível para a plataforma, o status ainda
lista as atribuições dele com o estado de atualização
`unknown (no builder for <platform>)`.

## Cache de compilação compartilhado no Nitro

Cada sandbox do Nitro mantém o cache de compilação do mbx dentro da VM dele. Use
um remoto S3 para reutilizar as saídas de compilação de Rust e C/C++ publicadas
pela CI:

```sh
mj ec2 create c8id.4xlarge --zone us-east-1a --runtime nitro --cpus 4 --memory-gib 8 \
  --mbx-remote s3://your-build-cache/mbx
```

O Mjolnir cria ou reutiliza um perfil de instância EC2 somente leitura e grava o
remoto na configuração da máquina. Use `--mbx-remote-region` se o bucket estiver
em outra região. Se a AWS negar a configuração ou a vinculação do perfil, o
Mjolnir informa a negação e cria o host com o remoto desativado.

Para um host existente, vincule um perfil de instância e defina as mesmas chaves
em `~/.config/mjolnir/config.toml`:

```sh
aws ec2 associate-iam-instance-profile --instance-id i-0123456789abcdef0 \
  --iam-instance-profile Name=your-nitro-cache-reader
```

```toml
[machines.nitro-builder.build_cache]
remote = "s3://your-build-cache/mbx"
remote_region = "us-east-1" # Optional. Defaults to the Nitro host's region.
```

Uma função que você mesmo vincula precisa de `s3:GetObject` para os objetos sob o
prefixo do cache e de `s3:ListBucket` incondicional no bucket do cache. O S3 pode
informar um objeto ausente como AccessDenied quando a função não consegue listar o
bucket. O proxy do Nitro nunca expõe a listagem do bucket aos convidados.
Verifique o acesso do host com `mj doctor`. [Permissões do S3 GetObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObject.html)

O namespace tem como padrão o `owner/repository` do GitHub, como escrito na
configuração `github` do bundle, incluindo as maiúsculas e minúsculas. Defina
`mbx_namespace` em um repositório do bundle para substituí-lo ou para habilitar um
repositório local sem origem no GitHub. Use o mesmo valor na CI. Um sandbox pode
ler os namespaces de todos os repositórios do bundle dele. O repositório principal
dele fornece o namespace padrão, ou o primeiro repositório com namespace o fornece
quando o principal não tem nenhum.

Somente uma CI confiável deve ter acesso de gravação. Quem grava pode sobrescrever
resultados de compilação que outra sessão vai usar. Restrinja as permissões S3 da
função da CI ao namespace de cache dela. O host lê o S3 com a função da instância
dele e atende o convidado por meio de um proxy somente leitura. O mbx avisa sobre
HTTP simples, sem autenticação, no link entre convidado e host, porque o HTTP
simples não protege o tráfego contra leitura ou modificação em trânsito. Use o
link privado do Nitro para esse endpoint.

O workflow a seguir supõe que a sua configuração de CI instalou o `mbx` fixado e a
toolchain do projeto. Substitua `main` pela sua branch padrão protegida. Configure
o modelo de subject do OIDC do GitHub com
`include_claim_keys: ["repo", "ref", "event_name"]`. A política de confiança da AWS
precisa comparar o audience com `sts.amazonaws.com` e o subject com o valor exato
do repositório, da branch e do evento de push confiáveis. Para um subject baseado
em nomes, use `repo:your-org/your-repo:ref:refs/heads/main:event_name:push`.
Inclua os IDs do proprietário e do repositório se o seu repositório usa subjects
imutáveis. Isso restringe as credenciais da AWS mesmo que alguém altere o gatilho
do workflow. [Personalização do subject do OIDC do GitHub](https://docs.github.com/en/actions/reference/security/oidc#customizing-the-subject-claims-for-an-organization-or-repository)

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

## Limites

O mise cobre toolchains de linguagens, ferramentas de linha de comando e pacotes do
sistema. Tudo o que ele não consegue expressar pertence a uma imagem personalizada:
crie-a como quiser e defina o `image` do destino. O mj continua fornecendo o worker
e as pontes dos harness nela e continua executando a etapa de ferramentas do
projeto por cima. Consulte [Imagens personalizadas](/pt-br/custom-images/).
