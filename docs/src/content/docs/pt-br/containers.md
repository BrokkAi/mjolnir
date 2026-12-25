---
title: Destinos de contêiner
description: Configurar um destino de contêiner descartável para o Mjolnir e iniciar sua primeira sessão isolada.
sourceHash: "665e81e745a0"
---

## O que os destinos de contêiner oferecem

Cada sessão em um destino de contêiner é executada no próprio contêiner
descartável e rotulado, com um destes ambientes de execução: o Podman no Linux,
no WSL2 ou no Windows nativo com uma máquina Podman, o Docker com um daemon Linux
acessível (incluindo uma VM no macOS ou o Docker Desktop no Windows nativo)
ou o ambiente de execução `container` da Apple no macOS 26 ou mais recente em
Apple silicon. Esses ambientes de execução podem ser executados no host
controlador ou em um host compatível via SSH. O isolamento em contêiner sempre
seleciona a política de execução `unconstrained` do Mjolnir. A configuração
`permissions` só está disponível para um ambiente de execução bare em uma
máquina SSH. O Mjolnir traduz a política para o controle próprio do harness
selecionado: `agent-full-access` no Codex, `bypassPermissions` no Claude Code,
`auto` no Kimi Code, a flag de inicialização `--always-approve` no Grok Build, a
configuração `"permission": "allow"` no OpenCode ou o `permission_mode` `allow`
no DSH.
O Muse prepara `:ask-me`, seleciona as aprovações `allowAll`, desativa a revisão
automática do muse-acp e desativa apenas a sandbox (`--disable-sandbox`), de
modo que ele é executado sem verificações de permissão, como o OpenCode. O
adaptador `muse-native` seleciona o modo `allowAll` dele e inicia o `muse acp`
com `--disable-sandbox`. O controle de todos os outros harness aprova todas as
chamadas. Observe que o modo do Kimi Code se chama `auto`, mas não é uma
política de guardião que aprova apenas chamadas de baixo risco.

As sessões bare no localhost preservam as aprovações configuradas. Codex,
Claude Code, Grok Build, Muse Code e Antigravity oferecem modos de guardião.
Kimi Code, OpenCode e DSH não oferecem: eles perguntam antes de usar
ferramentas (o OpenCode por meio de um hook que o Mjolnir adiciona, o DSH antes
de cada gravação, comando e chamada de ferramenta MCP) e executam todos os
comandos diretamente no host, sem sandbox, por isso o
[guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) responde a essas
solicitações.

O conteúdo do repositório de uma sessão em contêiner sempre vem de um clone
pela rede. Uma sessão local que executa o agente em um diretório desta máquina
ainda pode ser movida ou retomada em um contêiner: o Mjolnir tira um novo
snapshot dessa cópia de trabalho, o contêiner clona o próprio remoto de rede da
cópia de trabalho, e o snapshot restaura os commits sem push da cópia de
trabalho e as alterações preparadas e não preparadas dela em arquivos rastreados sobre o
clone em `/workspace/<session id>/<directory name>`. Cada sessão recebe o
próprio diretório em `/workspace`, de modo que duas sessões em um mesmo host
nunca trabalham no mesmo caminho; as sessões cujo contêiner foi criado antes
desta versão mantêm o `/workspace` compartilhado. Os arquivos não rastreados, os que o Git ignora e
tudo o que está fora da cópia de trabalho não são levados, e uma cópia de
trabalho sem remoto de rede não pode se tornar um espaço de trabalho de
contêiner. Consulte
[Retomar uma sessão local em um contêiner](/pt-br/sessions/#retomar-uma-sessão-local-em-um-contêiner).

Suspender uma sessão primeiro grava e verifica um arquivo de recuperação e
depois remove exatamente aquele contêiner. Nenhum espaço de trabalho mutável da
sessão persiste depois da sessão, exceto o que o arquivo de recuperação
capturou e o que você enviou por push para um remoto. O Mjolnir pode manter
objetos Git somente leitura no cache de clones do host descrito abaixo.

As sessões Podman e Docker, locais ou via SSH, montam um volume privado
separado, armazenado em disco, em `/tmp`. Os arquivos temporários usam
diretamente o sistema de arquivos do host em vez da camada gravável do
contêiner, sem consumir uma alocação de memória tmpfs. O diretório tem as
permissões `1777` habituais e funciona com usuários de imagem que não são root.
Um diretório anexado explicitamente em `/tmp` mantém o comportamento
configurado.

Os arquivos temporários ficam fora dos pontos de controle. Suspender ou
destruir a sessão remove o contêiner e o volume temporário dela. Os upgrades do
daemon, a ação normal Reiniciar o agente e os upgrades de contêiner que preservam o
armazenamento mantêm o armazenamento e os arquivos temporários existentes. Os
contêineres mais antigos mantêm o layout de montagem original; a ação Reiniciar nunca
cria silenciosamente um novo contêiner para alterar esse layout.

Nas sessões Podman que usam um volume de espaço de trabalho ou um armazenamento
de espaço de trabalho gerenciado pelo host, a montagem cobre
`/workspace/<session id>`; o diretório pai `/workspace` em si continua na
camada gravável do contêiner. As sessões legadas cujo espaço de trabalho
registrado é `/workspace` mantêm esse local de montagem. Mantenha os resultados
duráveis dentro dos diretórios dos repositórios do projeto: arquivos arbitrários
em outros lugares do volume do espaço de trabalho não entram nos pontos de
controle.

## Pré-requisitos

Instale cada ambiente de execução que você quer usar como destino:

- **Podman sem root 4.0 ou mais recente** no Linux ou no WSL2. Consulte
  [Podman para o Mjolnir](/pt-br/podman/) para ver as etapas de instalação e
  verificação.
- **Uma máquina Podman** no Windows nativo, por exemplo a partir do Podman Desktop.
  Consulte [Windows nativo](/pt-br/podman/#windows-nativo).
- **Docker com um daemon Linux acessível**, incluindo o Colima no macOS e o
  Docker Desktop no Windows nativo. Consulte [Docker para o Mjolnir](/pt-br/docker/)
  para ver o contrato de OverlayFS e de ciclo de vida dele, e
  [Windows nativo](/pt-br/docker/#windows-nativo).
- **A CLI `container` da Apple** no macOS 26 ou mais recente em Apple silicon.

As versões do controlador para Linux exigem a glibc 2.28 ou mais recente. Os
workers de sessão são binários musl estáticos separados: as duas arquiteturas
Linux são incluídas ao lado do `mj` como `mj-worker-<arch>-unknown-linux-musl`.
O controlador seleciona e envia o worker correspondente ao contêiner ou ao host
remoto. Os pacotes para macOS também incluem um `mj-worker` nativo para as
sessões bare locais.

## Imagens de sessão

A imagem de sessão padrão é `ghcr.io/brokkai/mjolnir/session-base:latest`, a
imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os
harness de agente pré-instalados em versões fixadas. O Mjolnir instala o worker
correspondente na sessão.
Depois da clonagem, **Instalar ferramentas do projeto** pergunta ao mise o que
os arquivos de receita e de versão do repositório, como `mise.toml`,
`rust-toolchain.toml` e `.nvmrc`, declaram e a imagem não tem. O harness inicia
imediatamente, e as ferramentas que faltam são instaladas em segundo plano; o
agente é avisado quando a instalação começa e quando termina. Uma instalação de
ferramentas que falha produz um aviso visível com o caminho do log.

Declare as dependências em [Ambientes de projeto](/pt-br/project-environments/).
Para não instalá-las em cada novo contêiner, use `mj image build` para publicar
uma imagem de projeto e `mj image status` para verificar a atribuição dela. As
imagens de projeto substituem a imagem do destino para a plataforma delas. Você
também pode definir a `image` de um destino diretamente; consulte
[Imagens personalizadas](/pt-br/custom-images/).

Os contêineres Podman locais e via SSH recebem `--cap-add=PERFMON`. A criação de
perfis de desempenho com o Podman sem root também exige que o
`kernel.perf_event_paranoid` do host esteja definido como 1 ou menos e um perfil
seccomp que permita `perf_event_open` com `CAP_PERFMON`. Instale as ferramentas
de criação de perfis de desempenho na receita do projeto quando necessário.

## A imagem do daemon

O Mjolnir publica `ghcr.io/brokkai/mjolnir/daemon` para `linux/amd64` e
`linux/arm64` para o [modo de daemon em contêiner](/pt-br/daemon-container/). As
versões publicadas usam uma tag de versão imutável, e os builds de
desenvolvimento usam `:latest`. A imagem traz o Mjolnir e o worker dele. O
Mjolnir instala os harness sob demanda.

As verificações de cota são executadas ao lado do daemon e nunca iniciam um
contêiner. Codex, Grok e Claude Code usam uma CLI instalada no `PATH` do host; o
Grok também encontra a cópia no diretório `bin` do perfil dele. Se a CLI
estiver ausente, o Mjolnir prepara a mesma instalação gerenciada, na versão
fixada, usada pelos workers bare. Se a preparação falhar ou a plataforma não for
compatível, o relatório de cota explica por que o harness está indisponível. As
verificações de cota não fazem com que a imagem da versão publicada seja
baixada.

Os valores antigos de `[quota] runtime` (`auto`, `host`, `podman` e `docker`)
são aceitos, mas ignorados, e descartados quando a configuração é salva. Quando
o daemon é executado em um contêiner, ele prepara e executa as verificações de
cota dentro desse contêiner. O Claude Code no macOS lê o login dele no Keychain
do host.

A imagem do daemon traz o worker de sessão correspondente em
`/opt/mjolnir/mj-worker` e registra a identidade de build dele no rótulo
`org.brokk.mjolnir.worker-build`. Para as imagens de sessão que precisam de um
worker instalado, o Mjolnir copia o binário correspondente que está ao lado do
`mj`.

## Fazer upgrade das sessões

Fazer upgrade do `mj` reconecta aos workers existentes compatíveis e preserva os
contêineres deles. Os upgrades compatíveis que envolvem apenas o worker
acontecem dentro do contêiner existente, sob a reserva atômica de ociosidade do
worker. As novas sessões usam a nova imagem padrão; as sessões existentes
mantêm a imagem delas até uma operação explícita do usuário.
Um upgrade explícito de contêiner usa a imagem resolvida do destino e instala as
ferramentas do projeto depois que a cópia de trabalho é reanexada.
**Reiniciar o agente** sempre mantém o contêiner atual e o sistema de arquivos
dele.

**Fazer upgrade do contêiner e reiniciar…** está disponível no menu da sessão e
como alternativa na caixa de diálogo Reiniciar quando há uma imagem configurada
mais nova disponível. Revise as imagens atual e de destino antes de aceitar. O
upgrade reanexa as mesmas montagens do espaço de trabalho, temporária e do cache
de compilação. Ele transfere separadamente o diário privado do worker e o estado
do harness, sem reconstruir o espaço de trabalho a partir de um ponto de
controle. Os arquivos na camada gravável do contêiner, incluindo pacotes
instalados manualmente, podem ser perdidos; um ponto de controle não preserva o
ambiente inteiro.

Os workers ocupados concluem primeiro o trabalho aceito. Os upgrades pendentes
sobrevivem à substituição do daemon, não atrasam a transição do daemon e podem
ser cancelados antes que a substituição comece. Um upgrade que falha mantém o
armazenamento e a intenção de recuperação. São compatíveis os contêineres
Podman/Docker próprios, locais e via SSH, com espaços de trabalho graváveis
montados de forma independente. Espaços de trabalho apenas em camada (incluindo
os espaços de trabalho padrão do Docker), montagens transitórias de cópia na gravação,
contêineres filhos emprestados, Apple containers e substituições de mecanismo
não compatíveis produzem um erro de preservação antes de parar o worker.

Use `mj upgrade-container --session <id>` para visualizar, adicione
`--acknowledge-writable-layer-loss` para colocar na fila ou use `--cancel` para
cancelar uma solicitação pendente. A [API HTTP](/pt-br/api-reference/#upgrades-de-contêiner)
expõe a mesma semântica de visualização, confirmação e cancelamento.

## Escolher um ambiente de execução na interface

Crie uma sessão e escolha um ambiente de execução local no seletor de destino. O
Mjolnir verifica a disponibilidade dele em segundo plano e bloqueia as opções
indisponíveis. Inicie um serviço parado e depois pressione **prefix+shift+r**
para verificar novamente.

Use **prefix+s Configurações → Ambientes de execução** para substituir a imagem
do contêiner, os padrões de recursos ou o ambiente, ou para adicionar uma
conexão SSH ou EC2.

Uma imagem simples como `ubuntu:24.04` ainda funciona se você a informar aqui: o
Mjolnir instala o Git e a GitHub CLI pelo gerenciador de pacotes da imagem e
baixa ele mesmo os artefatos do Node e dos harness na primeira vez que uma
sessão precisa deles. Esse trabalho é executado dentro de cada novo contêiner, o
que torna mais lento o início da sessão. Uma imagem de projeto pré-construída
evita repetir a instalação das ferramentas do projeto.

Os destinos de contêiner usam `pull_policy = "auto"` por padrão. Com esse
padrão, as inicializações do Podman e do Docker não esperam por um registro:
elas partem da imagem que o host já tem e só fazem o pull quando o host não tem
nenhuma cópia.

Alguns segundos depois que o daemon do Mjolnir inicia, ele baixa todas as
imagens de contêiner configuradas que o host não tem, para que a sua primeira
sessão não espere pelo registro. Podman local, Docker local, Podman via SSH,
Docker via SSH, Apple container e Apple container em uma máquina SSH participam
todos. O dashboard mostra "Downloading image ..." enquanto um download está em
andamento e "Image ... is ready" quando ele termina. Se você criar uma sessão
enquanto a imagem dela ainda está sendo baixada, a sessão mostra uma etapa
"Pull image" e aguarda esse download em vez de iniciar um segundo.

O daemon também atualiza, uma vez por hora, as imagens remotas `:latest`
elegíveis e remove as imagens órfãs que cada pull deixa para trás. As tags com
versão e as referências por digest são baixadas uma vez, se estiverem ausentes,
e depois apenas verificadas, porque o conteúdo delas não pode mudar. Uma imagem
`localhost/...` não pode ser baixada de forma alguma; se ela estiver ausente, o
daemon informa isso uma única vez em vez de a cada hora.

Defina `pull_policy` ao lado de `image` como `always`, `newer`, `missing` ou
`never` quando um destino precisar de uma política explícita. No Podman e no
Docker, `always` ou `newer` faz o pull durante a inicialização e é atualizado a
cada hora em segundo plano. O Apple container avalia a política durante o
provisionamento. Somente `never` mantém uma imagem totalmente fora do download
na inicialização. Os contêineres em execução existentes nunca são substituídos
no lugar.

## Cache de clones Git

Podman local, Docker local, Podman via SSH, Docker via SSH, Apple container e
Apple container em uma máquina SSH guardam todos em cache os objetos dos
repositórios GitHub em `~/.cache/mjolnir/git` do usuário do host do contêiner.
Antes da inicialização, o Mjolnir atualiza um espelho bare e cria um snapshot
isolado da sessão, cujos objetos imutáveis são compartilhados com hardlinks
comuns do sistema de arquivos. O snapshot é montado como somente leitura, e o
clone normal dentro do contêiner pega emprestados os objetos dele, de modo que a
seleção de branch, os filtros de checkout e o comportamento do Git específico
da imagem continuam inalterados.

Isso é uma otimização, e não um pré-requisito. Se o Git do host, as credenciais
ou a clonagem local com hardlinks estiverem indisponíveis, o Mjolnir informa a
falta no cache e usa o clone normal pela rede. A primeira inicialização ainda
preenche o espelho completo. O Mjolnir remove os snapshots das sessões depois do
contêiner delas, remove os espelhos sem uso há 30 dias e aplica um limite
flexível de 20 GiB, descartando primeiro o que foi usado há mais tempo. O cache
pode conter objetos de repositórios privados e é criado com permissões apenas
para o usuário. Você pode remover `~/.cache/mjolnir/git/mirrors` enquanto
nenhuma inicialização o estiver atualizando; não remova o diretório `sessions`
enquanto houver contêineres gerenciados em execução.

## Verificar com `mj doctor`

```console
mj doctor --json
```

Isso exibe um array legível por máquina de verificações de pré-requisitos.
Resolva cada verificação informada como `fixable` — cada uma inclui o que está
errado e como corrigir — e depois execute `mj doctor --json` novamente. Repita
até que não reste nenhuma. O conjunto de verificações que o Mjolnir executa
ainda está crescendo, portanto trate o status `fixable` como a referência, em
vez de procurar nomes de verificações específicos.

Quando todas as verificações passarem, execute o mesmo comando com `--smoke`
para um teste de ponta a ponta: ele cria e remove um contêiner descartável,
confirmando que o caminho completo funciona além das verificações estáticas de
pré-requisitos. No Docker, isso também verifica um anexo de diretório
temporário. Ele verifica a cópia na gravação e a limpeza de volumes no Docker
nativo do Linux e o acesso somente leitura no Docker baseado em VM.

```console
mj doctor --json --smoke
```

## Primeira sessão

```console
mj
```

Isso abre a interface de terminal do Mjolnir. Pressione **Criar** ou
**prefix+c** de qualquer lugar para abrir o assistente completo de nova sessão.
Ele orienta você na escolha de um perfil, de um destino e de um bundle.

Antes da inicialização, você pode dimensionar a alocação de CPU e de memória do
contêiner. O assistente começa com a alocação memorizada para aquele host
físico ou com 4 CPUs e 8 GiB quando nenhuma alocação foi memorizada. A menor
alocação aceita é de 2 CPUs e 4 GiB. Marque **Salvar como dimensionamento
padrão** para memorizar o tamanho selecionado para aquele host físico; deixe
desmarcado para manter o padrão anterior:

| Tecla | Efeito |
| --- | --- |
| `+` | Dobra a alocação atual |
| `-` | Reduz a alocação atual pela metade |
| `c` | Adiciona 8 CPUs |
| `m` | Adiciona 50% de memória |
| `r` | Volta à base de 4 CPUs/8 GiB |

O Mjolnir também mostra quanto de CPU e de RAM resta depois de contabilizar
todos os contêineres ativos no host físico e uma reserva para o sistema
operacional do host. Uma sobrealocação de CPU gera um aviso, e a
inicialização prossegue. O Docker e o Podman também permitem a sobrealocação
de RAM, com um aviso, inclusive em um Mac: os limites deles são tetos, não
memória reservada por contêineres ociosos. Somente os destinos `container` da
Apple recusam a sobrealocação de RAM, porque as VMs deles não devolvem ao
macOS a memória liberada. Criar, retomar e mover usam a mesma política. O
Mjolnir não para sessões automaticamente.

O assistente termina em uma tela de revisão em que você pode adicionar, editar
ou remover diretórios anexados antes da inicialização. Cada diretório anexado
tem um modo de acesso:

| Modo | Efeito |
| --- | --- |
| `ro` (padrão) | O contêiner pode ler o diretório, mas não alterá-lo. |
| `cow` | O contêiner grava em uma camada privada de cópia na gravação. O seu diretório no host nunca muda. |
| `rw` | As gravações do contêiner vão diretamente para o seu diretório no host. |

O Podman e o Docker constroem o `cow` com OverlayFS, que alguns sistemas de
arquivos não conseguem hospedar. Quando o Mjolnir encontra uma origem em NFS,
SMB, FUSE, um sistema de arquivos da família FAT ou outra overlay, o assistente
não oferece `cow` para ela, e um diretório anexado no modo `cow` já existente é
montado como somente leitura, com um aviso enquanto a sessão é iniciada. O Apple
container e o Docker por meio de um compartilhamento de arquivos de VM também
montam os diretórios anexados no modo `cow` como somente leitura, tanto em hosts
locais quanto via SSH. Os diretórios anexados com `rw` explícito continuam
graváveis.

Os novos contêineres de sessão do Podman sem root são executados com uid e gid
`0:0` no namespace de usuário padrão do Podman. O uid 0 do contêiner é mapeado
para a conta que executa o Mjolnir, de modo que os diretórios anexados de leitura e gravação,
o espaço de trabalho e o cache do mbx são graváveis, e os arquivos criados ali
pertencem a você no host. O Mjolnir define `HOME=/home/hel` ao criar esses
contêineres. Um shell de login root pode redefinir `HOME` como `/root`, o
diretório home da conta root no passwd; o Mjolnir grava as configurações de
identidade e de comportamento do Git herdadas em `/home/hel/.gitconfig`. A
configuração global do Git da sessão no worker inclui esse arquivo pelo caminho
absoluto, independentemente do `HOME` do worker ou do harness. O caminho
incluído é armazenado com as configurações de inicialização do worker e é
aplicado quando um worker reinicia, é retomado ou passa por upgrade. Os perfis
de harness continuam preparados em `/var/lib/hel/profiles/<session>`. Isso
evita copiar camadas da imagem e alterar a propriedade delas. Os contêineres
existentes mantêm o usuário e o HOME registrados quando foram criados; o Podman
exec usa esses padrões salvos quando uma sessão legada parada é retomada, e a
mesma inclusão absoluta da configuração do Git se aplica. O Docker e o Apple
container mantêm o comportamento existente de usuário da imagem.

## Cache de compilação (mbx)

As sessões Rust nos destinos de contêiner Podman e Docker podem compartilhar um
cache de compilação do [mbx](https://github.com/jdx/mr-boxington) por host de
contêiner quando esse host Linux tem o mbx 1.22.0 ou mais recente instalado. O
mbx envolve o Cargo: ele procura cada ação do compilador em um armazenamento
endereçado por conteúdo e restaura a saída em cache em vez de recompilar.
A segunda sessão que compila um projeto em um host reutiliza o trabalho da
primeira.

O Mjolnir ativa isso para uma sessão quando todas as condições a seguir são
atendidas:

- O destino é Podman ou Docker, local ou via SSH, incluindo o destino Podman de
  um host EC2 criado com `mj ec2 create`. O `container` da Apple e os destinos
  bare nunca recebem um cache de compilação.
- O repositório principal tem um `Cargo.toml` na raiz. Um workspace do Cargo em
  um subdiretório não é detectado.
- O diretório de cache resolvido está em um sistema de arquivos compatível com
  reflinks, que é o que torna a restauração de uma saída em cache praticamente
  gratuita.
- O host do contêiner tem o mbx 1.22.0 ou mais recente. Uma instalação ausente
  ou mais antiga deixa as sessões nesse host sem o cache compartilhado.

O diretório de cache fica no host do contêiner e é montado com leitura e
gravação no contêiner no mesmo caminho absoluto. Nada mais do Mjolnir é
armazenado nele. Cada sessão recebe a própria cópia do executável do host em
`mbx`, no diretório do worker dela, que o mecanismo de contêineres copia no host
do contêiner (nunca pela máquina que executa o Mjolnir), verifica dentro do
contêiner se está na versão esperada e renomeia para o lugar definitivo antes
de instalar o inicializador do Cargo do mbx. A cópia é atualizada sempre que o
worker da sessão é iniciado, passa por upgrade ou é restaurado, de modo que um
upgrade do mbx no host chega a uma sessão em execução na próxima reinicialização
desse tipo; uma compilação em andamento mantém o executável que já abriu. Se o
mbx nativo estiver ausente ou for antigo demais, a sessão é executada sem o
cache. Nada é sincronizado entre hosts, e o Mjolnir nunca executa a coleta de
lixo do mbx: o próprio mbx do host e a coleta automática dentro dos contêineres
são os únicos coletores.

Os contêineres leem um snapshot da configuração do mbx do host, tirado a cada
vez que o worker de uma sessão é iniciado e armazenado no diretório de controle
próprio do contêiner (`/var/lib/hel/mbx-config`), que a montagem compartilhada
não cobre. O snapshot mantém `cache_dir` e `[target] root` com os valores com
que o contêiner foi criado, porque somente esses caminhos são montados. Edite o
restante da configuração do host normalmente; as sessões aplicam a alteração na
próxima reinicialização.

Deixe o linker fora da configuração do host: qualquer seleção de linker do mbx,
gerenciada (`mold@<version>`) ou `path:`, faz o rustc
vincular por meio do `clang`, de modo que todas as imagens no host precisariam
do clang, e um linker `path:` também teria de existir nesse caminho dentro de
cada imagem. Um projeto que quer um linker mais rápido seleciona um gerenciado
no `.mbx.toml` do workspace dele e instala o clang por meio da
[receita do projeto](/pt-br/project-environments/):

```toml
# .mbx.toml at the repository root
[linker]
default = "mold@2.42.1"
```

### Configurações

O cache fica ativado por padrão onde é compatível. Configure-o em
**Máquinas → [máquina] → Caches de compilação** nas Configurações, ou
pesquise por **mbx**, **cache** ou **cache de compilação**. Cada máquina
controla o cache compartilhado pelos ambientes de execução de contêiner dela:

| Configuração | Padrão quando em branco |
| --- | --- |
| Ativado | Ligado quando o host tem um mbx compatível e o sistema de arquivos do cache é compatível com reflinks. |
| Diretório de cache | O diretório informado pela configuração do mbx do host. Um mbx ausente ou antigo demais não recebe um cache alternativo. |
| Limite de tamanho do cache | A própria configuração do mbx do host. Configure os limites na máquina com o mbx. |
| Vagas de compilação simultânea | A configuração do agendador do mbx do host, compartilhada por todas as compilações na máquina. |
| Orçamento de memória para admissão de compilações | A configuração do agendador do mbx do host. Ela pondera a admissão de compilações simultâneas; não é um limite rígido de memória. |

Os dois controles do agendador ficam em
`[machines.<id>.build_cache.scheduler]` no `config.toml`. Deixe qualquer um
deles em branco para usar o padrão do próprio mbx. A referência de configuração
documenta os tamanhos de memória aceitos e a opção `none`.

Abrir a página de cache de compilação de uma máquina consulta o host dela para
obter esses valores, de modo que cada campo em branco mostra o que uma sessão
ali realmente usaria, como `/mnt/fast/mbx-cache`. Quando as sessões nesse host
são executadas sem o cache, a página explica por quê. Se o mbx estiver ausente
ou for antigo demais, instale-o ou faça upgrade dele em
**Configurações › Configuração › Máquinas**.

O `mj doctor` verifica a versão nativa do mbx em cada host Podman ou Docker
configurado quando o cache de compilação está ativado. Uma versão ausente ou
antiga demais produz um aviso de que as sessões serão executadas sem o cache
compartilhado e aponta para **Configurações › Configuração › Máquinas**. O aviso
não faz o doctor falhar, porque o cache é opcional.

Quando o host tem `~/.config/mbx/config.toml`, o Mjolnir prepara uma cópia
privada dele para a sessão e a vincula dentro do contêiner, para que o mbx use
as configurações do próprio host. Se esse arquivo
mover `[target] root` para fora do diretório de cache, esse diretório também é
montado com leitura e gravação no próprio caminho.

Dentro da sessão, `cargo` é um pequeno inicializador que invoca o mbx da sessão
por meio do modo de shim do Cargo compatível; o mbx encontra o Cargo real da
imagem por baixo. O PATH da sessão também inclui um inicializador `mbx` para
essa mesma cópia do cache.
`mbx stats` informa o que o cache contém.

## Dois fatos úteis

Se a CLI `gh` na máquina que executa o Mjolnir estiver autenticada, o Mjolnir
sincroniza continuamente o token ativo do GitHub dela com todas as sessões não
locais ativas. Isso inclui contêineres gerenciados, EC2, Podman via SSH e
destinos SSH sem isolamento, e permite que o `gh` e os pushes Git por HTTPS
funcionem sem copiar chaves SSH. O token nunca entra em um arquivo de
recuperação. Os destinos SSH sem isolamento ficam, portanto, dentro do limite de
confiança do token; as sessões no localhost são deliberadamente excluídas. Um
login do slopcop nessa máquina chega às mesmas sessões da mesma forma, de modo
que um agente pode executar verificações do `slopcop` ali sem entrar novamente.

Se o Mjolnir ou o host travar, os contêineres que ele gerenciava podem ficar
órfãos — ainda em execução, mas sem acompanhamento no estado do Mjolnir. Use o
`mj recover` para encontrá-los e recuperá-los:

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
mj recover destroy --session <session-id> --target <target-id> --resource <container> --confirm <session-id>
```

O `scan` lista os contêineres gerenciados que existem, mas não estão no estado do
Mjolnir. O `adopt` reconecta um deles ao Mjolnir como uma sessão acompanhada;
adicione `--profile` e `--bundle` quando o órfão for anterior aos marcadores de
propriedade do Mjolnir e não puder ser associado automaticamente a um perfil e a
um bundle. O `destroy` remove um deles sem adotá-lo primeiro. Ele precisa de `--resource` com o nome do contêiner, que aparece na última coluna de `mj recover scan`. Sem `--resource`, o `destroy` não altera nada e mostra o comando completo para cada contêiner que poderia remover. O valor de `--confirm` precisa
repetir exatamente o ID da sessão, como proteção contra destruir o contêiner
errado.
Se uma sessão tiver mais de um contêiner no destino, o `adopt` também precisará de `--resource`.
