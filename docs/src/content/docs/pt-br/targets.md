---
title: Destinos
description: Comparar os destinos de execução locais, em contêiner, via SSH e na AWS e escolher o modelo certo de isolamento, projeto, recursos e ciclo de vida.
sourceHash: "d8785739075f"
---

Um ambiente de execução é um modelo de execução nomeado em `[targets.<id>]` e
indica a máquina em que é executado em `[machines.<id>]`. Uma sessão combina um
[perfil](/pt-br/profiles/), um destino e um
[bundle](/pt-br/workspaces-bundles/#os-bundles-definem-projetos-gerenciados) configurado
ou um diretório de projeto existente. O destino decide onde o trabalho é
executado, qual isolamento contém as ações irrestritas do agente, como o espaço
de trabalho é criado e o que é removido depois de uma parada verificada.

As opções de destino locais são fornecidas automaticamente, e nenhum comando de
configuração é necessário. As sessões são executadas neste computador até que
você indique ao Mjolnir outro lugar para executá-las.

## Executar em outra máquina

Escolha **Adicionar máquina** e informe o endereço SSH da máquina, como você
faria depois de `ssh`: `user@host`, `host:port`, um endereço
`ssh://user@host:port` ou um `Host` da sua configuração SSH. **Adicionar
máquina** está em cada lugar que lista onde uma sessão pode ser executada:

- no painel Destinos do dashboard, à direita da linha de título dele, e no
  menu sob o título (**Adicionar máquina…**);
- na etapa de destino dos assistentes de nova sessão, Retomar e Mover
  (**Adicionar máquina…**) e, quando um assistente pula essa etapa porque há
  apenas um ambiente de execução, na etapa em que ele para, ao lado de uma linha
  que diz onde a sessão é executada;
- na paleta de comandos (**Adicionar máquina**);
- na interface web e no aplicativo para desktop, na página Destinos e abaixo da
  lista de destinos de Nova sessão;
- no aplicativo para desktop, em **Onde as sessões são executadas**, na parte
  inferior da barra lateral, e na janela vazia.

O endereço é tudo de que o Mjolnir precisa. Ele dá à máquina o nome do host
(`builder` para `ubuntu@builder.example.com`) e preenche o host, o usuário e,
quando você informa uma, a porta. A conexão é OpenSSH simples, então as chaves
e os jump hosts vêm da sua configuração SSH; a página da máquina em **Configurações → Máquinas** também
tem um arquivo de chave e argumentos SSH extras.

O Mjolnir pergunta à máquina o que ela consegue executar assim que você informa
o endereço, com uma única chamada SSH, e a página da máquina mostra a resposta
abaixo das configurações dela. Uma máquina que responde recebe um ambiente de
execução para cada coisa encontrada ali: um worker bare e Podman, Docker ou
Apple container, onde algum deles estiver instalado. Uma máquina que não
responde é indicada com o motivo e a correção, por exemplo instalar a sua chave
pública com `ssh-copy-id`; **Testar** na página dela pergunta novamente depois
que você corrigir o problema.

Salve, e os novos ambientes de execução aparecem no painel Destinos e nos
assistentes. Um assistente que você deixou para adicionar a máquina abre de novo
na etapa de destino dele; na interface web e no aplicativo para desktop,
**Voltar para Nova sessão** ou **Voltar para Destinos** leva você de volta assim
que a máquina é salva. Sempre que a configuração ganha uma máquina, por qualquer
um desses caminhos ou por uma edição do `config.toml`, o daemon pergunta a ela,
em segundo plano, o que ela executa, e um aviso diz o que ela executa ou por que
não executa nada.

## Usar outro ambiente de execução neste computador

Instale o Podman ou o Docker (ou o Apple container no macOS 26 com Apple
silicon). O Mjolnir encontra o mecanismo na próxima verificação e lista um
ambiente de execução para ele; nada precisa ser configurado. Até lá, o
assistente de nova sessão e a página Destinos dizem que nenhum mecanismo de
contêineres foi encontrado aqui e que basta instalar um. **Detectar ambientes de
execução** consulta este computador e todas as máquinas de uma vez, adiciona o
que cada um passa a executar e diz por que deixou algo de fora. Ele fica em
**Configurações → Ambientes de execução** no terminal e na interface web e, na
interface web e no aplicativo para desktop, também na página Destinos e abaixo
da lista de destinos de Nova sessão. **prefix+s Configurações → Ambientes de execução**
altera a imagem, o tamanho e as permissões de um ambiente de execução e o
desativa.

## O que o Mjolnir verifica

O Mjolnir verifica o que existe quando o dashboard inicia, cada vez que você
abre o seletor de nova sessão ou de retomada e quando a configuração ganha uma
máquina, em segundo plano. Ele examina este computador diretamente e
cada máquina SSH com uma única chamada SSH, e adiciona o que é
novo: um ambiente de execução para cada mecanismo que uma máquina passa a
executar (Podman, Docker, Apple container ou um worker bare), em todas as
máquinas. Os seletores listam apenas o que a verificação mais recente encontrou
ali. Nada é exibido como "verificando": até que uma resposta chegue, o seletor
mostra a última, e a lista só muda quando chega uma resposta. Um ambiente de
execução que deixou de existir, como um Docker que parou ou um host que não
respondeu, fica de fora e é indicado abaixo da lista com o motivo e a correção;
um ambiente de execução local padrão cujo mecanismo nunca foi instalado fica de
fora sem uma linha própria e, quando nenhum deles está instalado, uma única
linha diz isso. Uma máquina que ainda não tem nenhum ambiente de execução diz
por quê nas Configurações, no
seletor e no `mj doctor`. A inicialização ainda verifica o ambiente de
execução, de modo que um que desapareça depois da última verificação é recusado
com o motivo.

Um ambiente de execução que você não quer fica desativado com
`enabled = false`; a detecção nunca adiciona de volta um tipo que a máquina já
tem configurado, ativado ou não:

```toml
[targets.builder-docker]
enabled = false
kind = "docker"
machine = "builder"
```

Configurações → Ambientes de execução tem a mesma caixa de seleção Ativado. Um
ambiente de execução desativado fica fora de todos os seletores e é recusado
pela inicialização, pela retomada e pela movimentação; as sessões que já estão
nele continuam em execução. **prefix+shift+r** no dashboard atualiza a
capacidade dos hosts e verifica novamente o que existe. **Atualizar** no menu
sob o título Destinos do dashboard faz o mesmo (clique no título ou pressione
`.` enquanto o painel estiver em foco). **Adicionar máquina…**, no mesmo menu,
pede o endereço SSH de uma nova máquina, **Ambientes de execução…** abre
Configurações → Ambientes de execução e
**Máquinas…** abre Configurações → Máquinas. O comando opcional
`mj doctor --smoke` testa a criação e a remoção de contêineres.

## Matriz de recursos

| Ambiente de execução | Máquina | Limite de isolamento | Projeto da nova sessão | Diretórios complementares | Escolha de recursos | Ciclo de vida do destino |
| --- | --- | --- | --- | --- | --- | --- |
| `bare` | `local` (máquina controladora Linux, macOS ou Windows nativo) | nenhum | Diretório local existente, opcionalmente um clone Git isolado | não | definidos pelo host | A máquina e o diretório escolhido pelo usuário persistem; um clone gerenciado é arquivado e descartado ao suspender. |
| `bare` | uma máquina `ssh` (host Linux remoto nomeado) | nenhum além do host/da conta | Diretório Git remoto existente, opcionalmente um clone isolado | não | definidos pelo host | O host e o diretório escolhido pelo usuário persistem; o clone gerenciado e as áreas de preparação são descartados ao suspender. |
| `podman` | `local` (Linux, WSL2 ou Windows nativo com uma máquina Podman) | contêiner sem root | Bundle | montagens de cópia na gravação ou somente leitura | CPU e memória | O contêiner e o armazenamento do espaço de trabalho são removidos depois de uma parada verificada. |
| `podman` | uma máquina `ssh` Linux | contêiner sem root | Bundle | montagens de cópia na gravação ou somente leitura no host remoto | CPU e memória | O contêiner remoto e o armazenamento do espaço de trabalho são removidos depois de uma parada verificada. |
| `docker` | `local` com um daemon Docker Linux (incluindo uma VM no macOS ou o Docker Desktop no Windows nativo) ou uma máquina `ssh` | contêiner Docker | Bundle | visões OverlayFS de cópia na gravação ou somente leitura | CPU e memória | O contêiner e o volume gerenciado do espaço de trabalho são removidos depois de uma parada verificada. |
| `apple-container` | `local` (macOS 26+ com Apple silicon) | VM do Apple container | Bundle | montagens somente leitura | CPU e memória | O contêiner é removido depois de uma parada verificada. |
| `apple-container` | uma máquina `ssh` (macOS 26+ com Apple silicon) | VM do Apple container no Mac remoto | Bundle | montagens somente leitura no host remoto | CPU e memória | O contêiner remoto é removido depois de uma parada verificada. |

“Parada verificada” significa que o Mjolnir criou um arquivo de recuperação e
verificou o SHA-256 dele no controlador antes de desmontar o recurso. Consulte
[Durabilidade e recuperação](/pt-br/durability/).

## Versões dos harness

O Mjolnir instala e mantém em cache os ambientes de execução de harness, nas
versões fixadas, para cada sessão bare, nesta máquina, em uma máquina SSH e em
uma instância EC2. Cada sessão usa uma cópia preparada dos arquivos da lista de
permissões e das credenciais do perfil selecionado, enquanto o ambiente de
execução dela é gerenciado independentemente
de comandos como `codex` instalados para uso nativo no terminal. Os contêineres
usam os ambientes de execução fornecidos pela imagem deles.

Os novos workers usam as versões incluídas no seu build do Mjolnir. Faça
upgrade do worker de uma sessão existente para adotar essas versões; os workers
em execução mantêm o ambiente de execução atual até passarem por upgrade.

## Política de execução

O Mjolnir seleciona o comportamento de aprovação a partir do ambiente de
execução e depois o traduz para os controles do harness escolhido. *Guardião*
significa que o agente pergunta (ou um revisor automático decide) antes de ações
arriscadas; *yolo* significa que ele pode agir sem perguntar, o que só é seguro
dentro de uma sandbox:

| Ambiente de execução | Política efetiva |
| --- | --- |
| `bare` em `local` | Preservar as aprovações configuradas do perfil e do harness. |
| `bare` em uma máquina SSH, `permissions = "guardian"` | Preservar as aprovações configuradas. |
| `bare` em uma máquina SSH, `permissions = "yolo"` | Sem restrições. |
| Todos os ambientes de execução de contêiner | Sem restrições dentro do limite de isolamento. |

A tradução sem restrições é `agent-full-access` no Codex, `bypassPermissions`
com a sandbox desativada no Claude Code, `auto` no Kimi Code, aprovar sempre
com a sandbox desativada no Grok Build e `"permission": "allow"` no
`opencode.json` do OpenCode. O DSH seleciona o `permission_mode` `allow` do
dsh-acp. Todos eles aprovam todas as ações;
o modo do Kimi se chama `auto`, mas não é um guardião seletivo quanto ao risco.
O Muse, por sua vez, prepara `:ask-me`, seleciona as aprovações `allowAll`,
desativa a revisão automática do muse-acp e desativa apenas a sandbox
(`--disable-sandbox`), de modo que ele é executado sem verificações de
permissão, como os outros. O guardião do Muse em destinos sem isolamento é essa
mesma revisão, com a sandbox mantida ativada.

Codex, Claude Code, Grok Build, Muse Code e Antigravity trazem o próprio
guardião para os destinos sem isolamento. O guardião do Claude Code é o modo
Auto dele, a menos que o perfil defina
[`claude_permission_mode`](/pt-br/profiles/#escolher-o-modo-de-permissão-do-claude)
como Aceitar edições ou Manual. O Kimi Code pergunta antes de usar ferramentas de
acordo com as regras de permissão dele, o OpenCode pergunta antes de cada
chamada de ferramenta que pode alcançar algo fora do espaço de trabalho (um hook
que o Mjolnir adiciona; o padrão do próprio OpenCode não pergunta nada), e o
DSH, com o `permission_mode` `ask` do dsh-acp, pergunta antes de cada gravação,
comando e chamada de ferramenta MCP. Nenhum dos três tem
sandbox nem revisor próprio, por isso o
[guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) revisa cada uma
dessas solicitações em uma sessão do mesmo harness e do mesmo modelo que só pode
ler e passa a solicitação para você quando não consegue decidir. Leia
[Limites de segurança](/pt-br/security/) antes de escolher um destino sem
isolamento ou `yolo`.

## Ambientes de execução bare

Um ambiente de execução bare seleciona um diretório de projeto absoluto
existente em vez de um bundle. Um ambiente de execução bare local aceita uma
pasta simples; um ambiente de execução bare via SSH exige um projeto Git. Os
ambientes de execução bare não aceitam diretórios complementares anexados nem
dimensionamento de recursos de contêiner.

Para começar algo novo, informe uma pasta que ainda não existe e selecione
**Criar um novo repositório no GitHub aqui**. Consulte
[Começar um projeto do zero](/pt-br/workspaces-bundles/#começar-um-projeto-do-zero).

Em `local`, esse diretório não precisa ser uma cópia de trabalho Git, o Git não
precisa estar instalado, e um repositório novo não precisa ter o primeiro
commit. Essa pasta é um projeto por si só, identificado pelo caminho dela, e a
sessão inteira trabalha nela. Nada dela é capturado em um ponto de controle, e
nenhuma restauração toca nos arquivos dela, porque a pasta pertence a você e não
a uma cópia de trabalho gerenciada. Uma cópia de trabalho Git com commits
continua sendo necessária sempre que o Mjolnir precisa clonar ou mover o
projeto para um espaço de trabalho de bundle, e nos destinos SSH, que
identificam um projeto pelo repositório que ele compartilha com as sessões dele.

A revisão captura as alterações a partir do histórico do Git, então uma sessão
em um diretório local sem uma cópia de trabalho com commits é criada com a
revisão desativada. A página de revisão de Nova sessão diz isso antes que você
a crie, o `mj new` exibe o mesmo aviso, e `/review status` na sessão informa o
motivo. O `/review` informa que não há alterações Git para capturar.

O Git 2.39.5 ou mais recente é necessário no controlador e nos destinos bare via
SSH. O `mj doctor` verifica os dois locais. A revisão antes do push não consegue
revisar trabalho mesclado quando o Git é mais antigo.

### Bare nesta máquina

```toml
[targets.localhost]
kind = "bare"
```

`machine` tem `local` como padrão, por isso é omitido.

O diretório precisa existir localmente. Para um projeto Git, a revisão final
oferece **Criar uma cópia de trabalho isolada**. A opção vem marcada por padrão
para uma cópia de trabalho principal e desmarcada para uma árvore de trabalho
vinculada existente; você pode alterar qualquer uma das escolhas.
Quando marcada, o Mjolnir cria uma cópia de trabalho separada em
`.mj/clones/<session-id>` como um clone independente, começando na branch padrão
do remoto (ou na branch atual da origem, quando não há remoto) e preservando o
subdiretório selecionado. Os commits e as alterações de branch dela não movem
referências na cópia de trabalho de origem.
As alterações sem commit da origem permanecem na cópia de trabalho de origem.

Desmarque-a para usar o diretório selecionado diretamente. A escolha se mantém
ao parar e retomar. As pastas simples são usadas diretamente, com a caixa de
seleção desativada.

O bare local é executado em um controlador Linux, macOS ou Windows nativo. Ele
usa o `mj-worker` nativo instalado ao lado do `mj` (`mj-worker.exe` no Windows),
de modo que nenhum worker Linux é necessário para ele. Os destinos de contêiner e
remotos ainda precisam de um worker Linux estático; consulte
[Instalar](/pt-br/install/). Uma sessão bare local em um controlador Windows pode
criar, suspender, retomar e descartar um clone gerenciado em
`.mj/clones/<session id>`; um host Windows acessado via SSH continua sendo
executado apenas na cópia de trabalho selecionada.

Não há isolamento de processos, de sistema de arquivos nem de rede entre o
harness e a sua conta no controlador. O harness é executado a partir de uma
cópia preparada do diretório home do perfil configurado, como em todos os
destinos, mas essa cópia isola apenas o próprio estado: o harness ainda consegue
ler todo o seu diretório home, incluindo o diretório home do perfil. Use este
destino somente quando você confiar tanto no agente quanto na configuração de
aprovações dele.

### Bare em uma máquina SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

O assistente valida um diretório Git existente no host remoto. A mesma escolha
**Criar uma cópia de trabalho isolada** e os mesmos padrões se aplicam nesse
host. A máquina remota persiste entre as sessões. Os clones criados pelo Mjolnir
e as áreas de preparação de worker e de perfil têm o ciclo de vida gerenciado;
uma árvore de trabalho vinculada que você mesmo selecionou continua sendo sua.
`workspace_prefix` controla um caminho separado de ciclo de vida e limpeza por
sessão, e não o projeto selecionado nem o local da árvore de trabalho vinculada
dele.

O host não precisa de uma ponte de harness pré-instalada. Os workers instalam e
reutilizam, no cache do usuário remoto, exatamente a versão do harness fixada
pelo Mjolnir; um `dsh-acp` compatível que já esteja no `PATH` também pode ser
reutilizado. Os harness baseados em Node reutilizam um ambiente de execução
Node.js compatível do host; o DSH exige o Node.js 24.9 ou mais recente, e o
Mjolnir fornece um Node.js 24.24.0 gerenciado quando necessário. Kimi, Grok,
Muse e OpenCode são instalados a partir de artefatos com soma de verificação
conferida, baixados pelo Mjolnir; eles não exigem `curl`, `tar` nem um
instalador do fornecedor baseado em shell.
O Mjolnir nunca usa sudo para adicionar esses pré-requisitos nem recorre a outro
executável de harness do `PATH` remoto.

`permissions` aceita `guardian` ou `yolo` e tem `guardian` como padrão. Os
campos de conexão SSH da máquina incluem `identity_file` e `extra_args`.
Consulte [SSH e SSH Podman](/pt-br/ssh/) para os pré-requisitos do host, as
verificações de conexão e a limpeza dos espaços de trabalho.

## Destinos de contêiner

Todos os destinos de contêiner usam uma imagem e aceitam os campos opcionais
`pull_policy`, `platform`, `cpus`, `memory` e o `environment` do destino. Se
`image` for omitido, eles usam `ghcr.io/brokkai/mjolnir/session-base:latest`, a
imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os
harness de agente pré-instalados em versões fixadas. O Mjolnir instala o worker
em cada sessão. Depois da clonagem, a etapa
**Instalar ferramentas do projeto** usa o mise para instalar as ferramentas
declaradas pelo repositório, incluindo as versões em `rust-toolchain.toml` e
`.nvmrc`.

Use [Ambientes de projeto](/pt-br/project-environments/) para declarar
ferramentas e `mj image build` para publicar uma imagem com essas ferramentas já
instaladas. A atribuição de uma imagem de projeto substitui a imagem do destino
para a plataforma dela. Consulte [Destinos de contêiner](/pt-br/containers/) e
[Imagens personalizadas](/pt-br/custom-images/).

### Podman

```toml
[targets.podman]
kind = "podman"
```

O Podman sem root 4.0 ou mais recente é executado no Linux ou no WSL2 e, no Windows nativo, por meio de uma máquina Podman. Ele é o único ambiente de execução com armazenamento do espaço de trabalho configurável:
um volume nomeado por padrão, a camada do contêiner ou um caminho do host
gerenciado por meio de um helper fornecido pelo operador. O Podman rootful
e uma conexão remota configurada manualmente não são compatíveis; no Windows, o
Mjolnir usa por conta própria a conexão sem root da máquina.
Consulte [Podman](/pt-br/podman/).

### Docker

```toml
[targets.docker]
kind = "docker"
```

O Docker exige um daemon Linux acessível. O Mjolnir é dono de um volume
gerenciado para o espaço de trabalho da sessão e usa volumes OverlayFS
gerenciados para os diretórios complementares graváveis. A substituição
`workspace_storage` do Podman não é aceita. Consulte [Docker](/pt-br/docker/).

### Apple container

```toml
[targets.apple]
kind = "apple-container"
platform = "linux/arm64"
```

A CLI `container` da Apple exige Apple silicon e o macOS 26 ou mais recente.
Os diretórios complementares são montados como somente leitura; as visões
OverlayFS graváveis e as substituições de armazenamento do espaço de trabalho do
Podman não estão disponíveis. Consulte
[Apple container](/pt-br/apple-container/).

Um ambiente de execução `apple-container` em uma máquina `ssh` é executado nesse
Mac. Isso permite que um controlador Linux, ou um Mac Intel, alcance o Mac com
Apple silicon ao lado dele:

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Configurações › Ambientes de execução oferece esse ambiente de execução quando a
sondagem encontra o macOS 26 ou mais recente em Apple silicon com uma
instalação funcional do Apple container. O Mjolnir inicia um serviço parado ao
iniciar uma sessão.

### Podman em uma máquina SSH

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"

[targets.remote-podman]
kind = "podman"
machine = "builder"
```

A máquina guarda a conexão SSH; o ambiente de execução guarda todos os campos de
contêiner do Podman. O contêiner e qualquer volume do espaço de trabalho ficam no host remoto. Portanto, as origens
dos diretórios complementares são caminhos nesse host remoto, e não caminhos no
controlador. Consulte [SSH e SSH Podman](/pt-br/ssh/).

O Podman exige um host Linux. Em um Mac acessado via SSH, use o Docker ou o
Apple container. O Mjolnir adiciona os diretórios de `/etc/paths`,
`/etc/paths.d` e do prefixo do Homebrew para Apple silicon depois do `PATH`
próprio da sessão SSH, para que esses comandos fiquem disponíveis sem editar os
arquivos de inicialização do shell.

## AWS EC2

Crie um host Podman persistente com `mj ec2 create <instance-type> --zone us-east-1a --cpus 4 --memory-gib 8`.
Ele adiciona uma máquina SSH e um destino Podman. As sessões compartilham esse
host e o cache de compilação dele; encerrar uma sessão remove o contêiner dela.
`mj ec2 list --region us-east-1` lista os hosts gerenciados, e
`mj ec2 destroy <name> --region us-east-1` encerra um deles.
Consulte [AWS EC2](/pt-br/aws/) para as opções de armazenamento, ZFS, rede e
ciclo de vida.

## Bundles, clones e raízes do espaço de trabalho

Os destinos gerenciados — Podman, Docker, Apple container, Podman via SSH, Docker
via SSH, Apple container via SSH — clonam um bundle configurado em um novo
espaço de trabalho de sessão. `primary_repo` é o diretório de trabalho do agente,
e cada um dos outros repositórios é uma raiz adicional de espaço de trabalho do
ACP. Cada repositório clona a branch padrão do remoto de fetch de rede dele. Um
caminho `local` do lado do controlador fornece apenas os destinos de fetch e de
push pela rede configurados nele; nenhuma conexão Git de volta a esta cópia de
trabalho é criada.

As sessões bare locais e via SSH, por sua vez, escolhem um diretório de projeto
existente. Uma sessão isolada de um único repositório pode ser movida para uma
árvore de trabalho local sem isolamento quando o repositório de origem dela está
disponível e contém o histórico pré-requisito do arquivo.

Uma sessão local pode ser movida ou retomada no sentido inverso, para um destino
isolado, quando a cópia de trabalho dela é uma cópia de trabalho Git completa
nesta máquina com um remoto de rede (`https` ou `ssh`). O destino clona esse
remoto, e os commits sem push e os arquivos preparados, não preparados e não
rastreados da sessão são restaurados sobre o clone. Uma cópia de trabalho sem
remoto de rede continua restrita ao bare: adicione um remoto
(`git remote add origin <url>`) ou continue retomando em um destino bare. Um
subdiretório de uma cópia de trabalho, uma cópia de trabalho hospedada via SSH e
um bundle de vários repositórios não podem se tornar uma única cópia de trabalho
em nenhum dos sentidos. Uma pasta local simples não tem repositório a partir do
qual clonar, então ela também continua restrita ao bare.

O Muse Code aceita uma única raiz de espaço de trabalho do ACP, por isso exige um
bundle de um único repositório ou um único diretório de projeto bare existente,
sem diretórios complementares.
Consulte [Espaços de trabalho e bundles](/pt-br/workspaces-bundles/) para a
validação de repositórios, o estado com alterações, o cache do Git e a memória
do projeto.

## Diretórios complementares

Os fluxos de nova sessão e de retomada no terminal podem anexar diretórios que
não fazem parte do bundle. Cada diretório anexado tem uma origem absoluta, um destino
absoluto seguro e único e uma escolha de somente leitura. O destino padrão é
`/mnt/<source-name>`.

| Destino | Local da origem | Solicitação de gravação |
| --- | --- | --- |
| Podman local | Host controlador | Visão em overlay isolada do Podman. |
| Docker local | Host controlador | Volume OverlayFS gerenciado. |
| Apple container | Host controlador | Rebaixada para somente leitura. |
| Podman via SSH | Host remoto do contêiner | Visão em overlay isolada do Podman. |
| Bare local/via SSH | — | Não compatível. |

No Podman e no Docker, os sistemas de arquivos NFS, SMB, FUSE, da família FAT e
as overlays existentes não conseguem hospedar com segurança a overlay
solicitada. O Mjolnir os detecta e força o diretório anexado a ser somente
leitura, informando o motivo. As origens precisam ser caminhos absolutos de diretórios, e
os destinos precisam ser caminhos absolutos seguros e únicos, sem subir para o
diretório pai.

Os diretórios anexados são estado por sessão em `mj.sqlite3`, e não campos de destino no
`config.toml`. Eles podem ser alterados para o próximo ambiente criado
explicitamente pela paleta de comandos (**prefix+:**) → **Configurações do contêiner**, onde houver suporte. Consulte [Ciclo de vida das sessões](/pt-br/sessions/).

## CPU, memória e dimensionamento de instâncias

Para ver quanto de CPU, memória e disco resta em cada host antes de iniciar,
execute `mj hosts` (consulte a [referência da CLI](/pt-br/cli-reference/)); o
painel Destinos mostra os mesmos números.

Os valores `cpus` e `memory` de um destino de contêiner são valores alternativos
do backend para as solicitações de inicialização que não fornecem uma alocação
por sessão. O assistente do terminal não parte deles: ele começa com o tamanho
memorizado para aquele host físico ou com uma base de 4 CPUs e 8 GiB. Marcar
**Salvar como dimensionamento padrão** em uma nova sessão faz da escolha dessa
sessão o tamanho memorizado para o host. O tamanho mínimo aceito é de 2 CPUs e
4 GiB. A escolha por sessão substitui o valor alternativo. Depois,
**Configurações do contêiner** edita a mesma alocação em CPUs e GiB inteiros.

Se você alterar apenas o tamanho, o Mjolnir pode atualizar o contêiner Podman ou Docker da própria sessão sem despertar o worker estacionado. Limpar o tamanho personalizado restaura o padrão do destino. Remover todos os limites ou alterar os diretórios anexados pode exigir a confirmação da substituição do contêiner. Se a sessão não tiver contêiner, as configurações serão aplicadas na próxima criação. A capacidade do host considera o tamanho aplicado.

O tipo de instância do host EC2 é escolhido quando o host é criado. Os destinos
bare usam o host diretamente e não têm limite de recursos do Mjolnir.

Essas escolhas são controles de capacidade. O Mjolnir soma os limites de CPU e
de memória dos contêineres ativos que compartilham um host físico, reservando um
quinto da RAM física (no mínimo 2 GiB) para o sistema operacional. Uma sobrealocação
de CPU sempre gera um aviso, e a inicialização prossegue. Uma sobrealocação
de RAM também prossegue com um aviso no Docker e no Podman: os limites
de cgroup são tetos que um
contêiner ocioso não usa. Somente os destinos `container` da Apple tratam a RAM
como um compromisso rígido, porque as VMs deles não devolvem ao macOS a memória
liberada. Para esses destinos, a compressão, o swap e a memória recuperável não
aumentam o orçamento; um orçamento indisponível ou incompleto recusa a
inicialização. Criar, retomar e mover compartilham essa política. O Mjolnir
nunca para nem suspende sessões automaticamente.

## Política de pull de imagens

O `pull_policy` de contêiner aceita:

| Valor | Comportamento na inicialização |
| --- | --- |
| `auto` | Usar a imagem existente. Uma imagem ausente é baixada quando o daemon inicia; as tags móveis elegíveis também são atualizadas a cada hora. O Apple container a resolve durante o provisionamento. |
| `always` | Atualizar durante a inicialização. |
| `newer` | Atualizar quando o ambiente de execução é compatível com uma verificação apenas de versões mais novas; o Docker o trata como `always`. |
| `missing` | Fazer o pull somente se estiver ausente. |
| `never` | Nunca fazer o pull; falhar se estiver ausente. |

Atualizar uma imagem não altera os contêineres em execução. As novas sessões
usam a imagem atualizada; as sessões existentes exigem
**Fazer upgrade do contêiner e reiniciar…** e a confirmação explícita da perda da
camada gravável. Reiniciar mantém o contêiner e o sistema de arquivos atuais. As
referências por digest continuam fixadas, e as
tags com versão continuam em cache com `auto`: o daemon baixa qualquer uma delas
uma vez, se o host não a tiver, e depois apenas verifica se ela continua ali.
Uma imagem `localhost/`
ou `local/` não pode ser baixada de um registro, então uma ausente é informada
uma única vez como falha, em vez de ser tentada novamente e gerar um aviso a
cada hora. Somente `never` mantém uma imagem fora do download que o daemon faz
na inicialização.

## Ambiente do destino versus ambiente do perfil

Nos destinos de contêiner, `[targets.<id>.environment]` se torna o ambiente
dentro do contêiner do destino. `[profiles.<id>.environment]` configura o
harness e a ponte ACP. As variantes de destino AWS e bare não aceitam uma tabela
de ambiente do destino, mas o ambiente do perfil continua se aplicando aos
workers delas.

Não grave segredos em nenhuma das tabelas como strings simples: o `config.toml`
é copiado e lido como configuração comum. Escreva `{ from_secret = "NAME" }`
para ler o `secrets.toml` ao lado dele ou `{ from_env = "NAME" }` para ler o
ambiente do daemon; consulte [Segredos](/pt-br/configuration/#segredos-secretstoml).
Use o fluxo de login do harness para as credenciais do provedor e o fluxo de
token do GitHub do controlador para o acesso ao GitHub. Consulte
[Perfis e harness](/pt-br/profiles/).

Uma entrada de ambiente do destino em string simples é passada ao mecanismo de
contêineres como `--env`, então o contêiner a registra. Uma entrada que nomeia um
segredo não é: o mecanismo nunca vê o valor dela, então o `podman inspect` e os
registros de sessão do daemon guardam apenas a referência. O Mjolnir lê o
segredo cada vez que um worker é iniciado e o entrega ao worker, ao harness e
aos shells dele por meio do `launch.json` privado da sessão. Portanto, um
segredo que você troca entra em vigor na próxima ação Reiniciar da sessão, e uma
referência que deixa de ser resolvida interrompe essa inicialização com um erro
que a nomeia.

A única coisa que uma entrada vinda de um segredo não alcança são os comandos de
provisionamento do próprio Mjolnir, que são executados no contêiner antes que o
worker dele exista (instalando o Git e clonando o projeto). Coloque um valor de
que esses comandos precisam, como uma configuração de proxy, na tabela como uma
string simples.

## Referência completa dos campos

Os exemplos acima omitem intencionalmente os campos opcionais de conexão e de
armazenamento. Use a [Referência de configuração](/pt-br/configuration/) para
todos os campos aceitos, os padrões exatos e as restrições de validação. Use
[Solução de problemas](/pt-br/troubleshooting/) quando um destino parecer
configurado, mas falhar na verificação do doctor ou na inicialização.
