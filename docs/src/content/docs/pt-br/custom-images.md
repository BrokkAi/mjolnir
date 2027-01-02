---
title: Imagens de contêiner personalizadas
description: O que uma imagem de contêiner precisa fornecer para funcionar com qualquer ambiente de execução de contêiner local ou via SSH.
sourceHash: "cef989d3a600"
---

Por padrão, o Mjolnir usa `ghcr.io/brokkai/mjolnir/session-base:latest` para as
sessões em contêiner. Essa imagem é a imagem de sessão padrão do Mjolnir,
baseada no Ubuntu 24.04, com o Node.js e os harness de agente pré-instalados em
versões fixadas. Use `mj image build` para construir uma imagem por bundle a
partir da receita do mise do repositório ou defina a `image` de um destino como
uma imagem personalizada que cumpra o contrato abaixo. O
[modo de daemon em contêiner](/pt-br/daemon-container/) tem a própria imagem e
a própria configuração.

## O entrypoint

O mj inicia o contêiner de uma sessão de forma desanexada, executando `sh -c 'trap "" ...; exec sleep infinity'`
como comando (o trap faz com que os sinais enviados ao processo principal do contêiner não tenham efeito), e executa todos os comandos seguintes — o envio do worker, o Git, o harness
e a ponte ACP — com `exec` nesse contêiner em execução. A sua imagem
precisa de um shell POSIX e de um binário `sleep` no `PATH`. Além disso, ela não
precisa de nenhum supervisor de processos ou sistema de init específico.

## Git e GitHub CLI

Se o `git` ou o `gh` estiver ausente, o Mjolnir instala os dois por conta
própria na primeira vez que uma sessão precisar deles, usando o que encontrar
entre `apt-get`, `dnf`, `yum` ou `apk`, e configura `gh auth git-credential`
como o auxiliar de credenciais HTTPS para `github.com` e `gist.github.com`. Essa
instalação automática precisa de root ou de `sudo` sem senha dentro do
contêiner, além de um desses gerenciadores de pacotes.

Se a sua imagem é executada como um usuário não root sem `sudo`, ou usa outro
gerenciador de pacotes, inclua você mesmo o `git` e o `gh` na imagem. Em
qualquer caso, é o `gh` que permite que os pushes Git por HTTPS funcionem com o
token do GitHub que o Mjolnir sincroniza com a sessão (consulte
[Destinos de contêiner](/pt-br/containers/)).

O Mjolnir fornece ao harness as configurações do Git por meio de um arquivo de
configuração que pertence ao worker, indicado por `GIT_CONFIG_GLOBAL`. Esse
arquivo inclui primeiro a configuração global do próprio usuário da sessão, de
modo que as configurações da imagem e do usuário continuam valendo, e depois
aponta os auxiliares de credenciais de `github.com` e `gist.github.com` para o
wrapper `gh` do worker. Um arquivo é usado porque alguns harness removem, dos
processos que iniciam, os nomes de variáveis que se parecem com credenciais, o
que faria uma configuração equivalente por ambiente chegar apenas em parte.

## Pontes ACP

Para cada harness, o Mjolnir procura primeiro um binário de ponte incluído na
imagem, no `PATH`: `codex-acp`, `claude-agent-acp`, `kimi`, `grok`, `opencode` ou `dsh-acp`. Se não
encontrar nenhum, o worker instala o artefato exato fixado pelo Mjolnir em um
cache protegido por lease. Codex, Claude Code e DSH usam `npm ci`; os outros
harness usam os próprios artefatos diretos ou pacotes fixados. O Mjolnir
reutiliza o Node.js e o npm compatíveis da imagem ou baixa e verifica o Node.js
fixado no cache do usuário com o próprio cliente HTTPS. O DSH precisa do Node.js
24.9 ou mais recente; quando a imagem não tem um ambiente de execução
compatível, o Mjolnir fornece um Node.js 24.24.0 gerenciado. A instalação dos
harness não exige `curl`, `tar` nem um instalador de fornecedor baseado em
shell. O Codex também usa a instalação fixada quando a versão da ponte da imagem
difere da versão fixada pelo Mjolnir. A seleção e a instalação terminam antes
que o worker inicie uma sessão ACP.

As versões fixadas do Node.js para Linux são builds para glibc. Uma imagem musl
precisa fornecer o próprio ambiente de execução Node.js 22+ compatível ou uma
ponte incluída na imagem; o Mjolnir informa a falta do carregador da glibc antes
de baixar um arquivo inutilizável.

Um `opencode` incluído na imagem precisa ser o OpenCode 2, porque cada sessão
importa os logins dele com `opencode auth import` antes de iniciar.

A imagem de sessão padrão do Mjolnir inclui o `@brokkai/dsh-acp@0.8.4`. Em uma
imagem personalizada, o Mjolnir reutiliza um `dsh-acp` compatível no `PATH`
quando disponível; caso contrário, instala o pacote npm fixado no próprio cache
gerenciado de harness. O pacote empacota os binários da versão e o ambiente de
execução fixado do DSH e precisa do Node.js 24.9 ou mais recente. O Mjolnir
fornece um Node.js 24.24.0 gerenciado quando a imagem não tem um ambiente de
execução compatível. No Linux, é necessária a glibc 2.34 ou mais recente,
portanto imagens musl como a Alpine não conseguem executar o DSH.

Incluir as pontes em uma imagem personalizada evita esse custo de instalação.
As imagens do Codex devem instalar a versão da ponte fixada pelo
Mjolnir e definir `CODEX_PATH` como o executável do Codex instalado, para que a
ponte execute o provedor selecionado.

Os comandos de worker e de ponte que pertencem ao Mjolnir são iniciados com o
ambiente que o worker descobriu, e não em um shell de login próprio. Portanto,
as imagens precisam expor as ferramentas necessárias no `PATH` comum dos
processos; uma configuração de PATH que existe apenas em um dotfile do usuário
só fica visível se o próprio shell do usuário da imagem o ler durante a sondagem
de inicialização do worker. A interface `!command` documentada sempre executa o
comando por meio de `bash -lc`, portanto uma imagem personalizada também precisa
fornecer o `bash` no `PATH` para que essa interface funcione. Esses comandos
usam intencionalmente o ambiente de shell do usuário da sessão.

O Mjolnir pode instalar o Muse Code e o adaptador ACP dele sob demanda. Para
incluí-los em uma imagem personalizada, coloque o `muse-acp` no `PATH` e defina
`MUSE_CLI` como o caminho absoluto do executável nativo `muse`. O arquivo
`go/internal/harnessinstall/assets/muse/runtime.json` do instalador gerenciado lista a versão fixada
do binário nativo e as somas de verificação dele para cada plataforma.

## Ferramentas do projeto

Depois da clonagem, o worker instala na sua imagem também a receita do mise de
cada repositório (consulte [Ambientes de projeto](/pt-br/project-environments/)).
Ele usa um `mise` no `PATH` da imagem, se houver um; caso contrário, baixa o
mise estático fixado pelo Mjolnir, que funciona tanto em imagens glibc quanto
musl. As imagens que definem `MISE_DATA_DIR`, `RUSTUP_HOME` ou `CARGO_HOME`
mantêm esses valores, de modo que as ferramentas que você pré-instalou com o
mise são reutilizadas. Os repositórios sem receita deixam o ambiente da sua
imagem intacto. `[bootstrap.packages]` precisa de root ou de `sudo` sem senha e
de um gerenciador de pacotes compatível com o mise.

Também é possível fixar ferramentas em uma configuração global do mise. Uma sessão usa
o diretório `mise` sob o `XDG_CONFIG_HOME` da conta de login, ou `~/.config/mise` quando
ele não está definido (`/root/.config/mise` em uma sessão do Podman). Cada harness e cada
comando que ele executa recebem esse diretório como `MISE_CONFIG_DIR`, mesmo quando um
harness tem o próprio `XDG_CONFIG_HOME` preparado. Para escolher outra configuração,
defina `MISE_CONFIG_DIR` ou `MISE_GLOBAL_CONFIG_FILE` na imagem ou no ambiente do destino.

Se `MISE_DATA_DIR` não estiver definido, as ferramentas que uma sessão encontra ou instala
com o mise ficam em `/opt/mise` quando um repositório tem uma receita e, caso contrário, no
diretório do mise da própria conta de login, normalmente `~/.local/share/mise`. Isso vale
para todos os harness. Ao iniciar um contêiner, o Mjolnir cria `/opt/mise`, pertencente ao
usuário configurado do contêiner, se ele não existir. Um `/opt/mise` existente é mantido
como está.

O Mjolnir inicia as próprias pontes baseadas em Node com o Node que ele resolveu
para elas, e não com o `node` que aparece primeiro no `PATH`, de modo que um
projeto que fixa um Node mais antigo não afeta o harness.

## Espaço de trabalho e os arquivos do próprio Mjolnir

As sessões trabalham em `/workspace`. Separadamente, o Mjolnir grava o próprio
binário de relay da sessão e uma cópia preparada, filtrada por uma lista de
permissões, do perfil do harness (credenciais, configuração, skills e itens
semelhantes) em `/var/lib/hel/` dentro do contêiner — por exemplo,
`/var/lib/hel/workers/<session-id>` e `/var/lib/hel/profiles/<session-id>`.

Os novos contêineres de sessão do Podman são executados com uid e gid `0:0` no
namespace de usuário sem root padrão. O uid 0 do contêiner é mapeado para a
conta do host que executa o Mjolnir. Por padrão, o contêiner
usa o diretório home da conta root, `/root`, a menos que a imagem ou o ambiente
do destino defina outro. Os perfis de harness
continuam preparados em `/var/lib/hel/profiles/<session>`. Os workers e perfis
enviados passam a pertencer ao usuário configurado do contêiner antes que as
permissões deles sejam restringidas. O Docker e o Apple container mantêm o usuário
e o `HOME` definidos na imagem. Nesses mecanismos, esse usuário
precisa de acesso de gravação a `/workspace` e `/var/lib/hel`.

As imagens precisam de `chown` e `stat -c '%u:%g'` (o GNU coreutils e o BusyBox
fornecem ambos). A imagem de referência cria `/workspace` e `/var/lib/hel`
antes de mudar para o usuário `hel` dela; o mapeamento do uid 0 do Podman
sem root torna esses diretórios graváveis para as sessões do Podman sem
alterar os proprietários das camadas da imagem.

## Testes de navegador e ferramentas de criação de perfis de desempenho

Nada no contrato do contêiner exige qualquer um dos dois, mas a imagem de
referência inclui ambos para que estejam sempre disponíveis. Isso evita depender
da instalação de pacotes em tempo de execução, que pode estar indisponível com o
usuário configurado da imagem no Docker ou no Apple container.

O Chromium do Playwright precisa de um conjunto de bibliotecas compartilhadas do
X11, do GTK e de fontes que a maioria das imagens base omite. A imagem de
referência as instala com
`npx playwright@<version> install-deps chromium`, fixado na mesma versão do
Playwright que `tests/e2e/web/package.json` usa, e pré-instala o headless shell
do Chromium em `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright`, para que uma execução
de testes não precise de rede. Somente o shell é incluído, que é o que uma
configuração `headless: true` inicia; adicione você mesmo
`npx playwright install chromium` se precisar do Chromium com interface. Se a
sua imagem não tiver nada disso, execute
`npx playwright install --with-deps chromium` dentro da sessão antes dos testes
de navegador, o que exige root ou `sudo` sem senha.

Para a análise opcional de cobertura local, a imagem de referência traz o
componente `llvm-tools-preview` do rustup, o `cargo-llvm-cov` fixado e o `lcov`,
para que o `genhtml` possa renderizar a saída do lcov.

A imagem de referência também traz o `perf` (o `linux-perf` do Debian), o
`cargo-flamegraph`, o `samply` e o `heaptrack`. O `perf` depende do
kernel do host e da política do ambiente de execução, além da imagem: ele precisa
que `kernel.perf_event_paranoid` esteja definido como 1 ou menos no host, ou de
um ambiente que já forneça a capacidade necessária. O Mjolnir não tem nenhuma
chave de configuração para adicionar capacidades ao contêiner nem argumentos
arbitrários ao ambiente de execução.

## Métricas de recursos

O mj lê amostras de `/sys/fs/cgroup` (`memory.current`, `memory.max`,
`memory.swap.current`, `memory.swap.max`, `cpu.stat`, `cpu.max`) dentro do
contêiner para alimentar os números de CPU e de memória no painel de recursos.
Isso exige o cgroup v2. Se esses arquivos não puderem ser lidos, o comando de
amostragem falha, e o Mjolnir descarta silenciosamente essa amostra com falha
em vez de gerar um erro — a sessão continua funcionando normalmente, mas o
painel de recursos não mostra os números atuais dela. Nada na execução do
contêiner ou da própria sessão depende da presença do cgroup v2.

## O que você não pode substituir

A configuração do modelo de contêiner expõe exatamente sete chaves: `image`,
`platform`, `cpus`, `memory`, `environment`, `pull_policy` e
`workspace_storage`. A política de pull se aplica aos destinos Podman, Docker e
Apple container. Os três participam dos downloads de imagens em segundo plano e
das atualizações elegíveis de tags móveis, incluindo os destinos Podman e Docker
via SSH; a inicialização também avalia a política configurada. Um armazenamento
de espaço de trabalho diferente do padrão é exclusivo do Podman; os destinos
Docker e Apple o rejeitam.
Não há nenhuma chave de configuração
para argumentos extras arbitrários do ambiente de execução de contêiner. O
Mjolnir deriva ele mesmo o restante do comando de execução — o nome do contêiner
gerado e os rótulos de propriedade `dev.mj.session`, `dev.mj.managed` e
`dev.mj.instance` que ele usa para encontrar e recuperar os próprios contêineres
mais tarde — e valida que nada possa substituí-los antes de iniciar um
contêiner.

## Exemplo de destino

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
# Selects the image platform and the matching mj worker architecture.
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.podman.environment]
# Extra container environment variables, merged in at container start.
RUSTFLAGS = "-D warnings"
```

Use `kind = "docker"` em uma tabela `[targets.docker]` para o mesmo contrato de
imagem no Docker.
