---
title: Instalar o Mjolnir
description: Instalar o controlador do Mjolnir 2 e os workers incluídos no Linux, no macOS, no WSL2 ou no Windows nativo.
sourceHash: "e0ded980c920"
---

O controlador do Mjolnir é executado no Linux e no macOS. No Windows, use uma distribuição Linux no WSL2; um build nativo para Windows também é publicado como prévia (consulte [Windows nativo](#windows-nativo-prévia)).

O instalador de versões é o caminho mais simples. O pacote npm e a fórmula do Homebrew instalam o mesmo pacote de versão. O Mjolnir é escrito em Go, e uma versão é um build dele para cada plataforma; para trabalhar no próprio Mjolnir, consulte [Compilar a partir do código-fonte](#compilar-a-partir-do-código-fonte). Se o seu `mj` for da versão 3.1.0 ou anterior, consulte [Migrar de uma versão em Rust](#migrar-de-uma-versão-em-rust).

## Instalador de versões

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash
```

O instalador seleciona a versão para a arquitetura atual do Linux ou do macOS, verifica os artefatos baixados com os arquivos de soma de verificação publicados ao lado deles (uma versão sem esses arquivos é recusada) e os instala em `~/.local/bin` por padrão. Um pacote de versão contém:

- `mj`, o controlador de terminal e a CLI
- `mj-voice-worker`, usado para o ditado local
- workers de sessão Linux estáticos para x86_64 e ARM64, para destinos remotos e de contêiner
- no macOS, um `mj-worker` nativo para as sessões bare locais

No Linux, `mj` e `mj-voice-worker` carregam a glibc do sistema por meio do
carregador GNU padrão; somente os workers de sessão são binários estáticos. O
Alpine e outras distribuições musl não são destinos das versões do controlador.

Instale o Git 2.39.5 ou mais recente no controlador. O Mjolnir usa o Git no host
e nos destinos SSH; o `mj doctor` verifica a versão local do Git e os destinos
SSH bare configurados. As versões mais antigas não conseguem revisar o trabalho
mesclado antes do push.

Se `~/.local/bin` ainda não estiver no `PATH`, o instalador se oferece para atualizar o perfil do shell detectado. Abra um novo shell antes de executar `mj` ou adicione você mesmo o diretório ao `PATH`. A última linha do instalador diz para executar `mj`; consulte [Primeira execução](#primeira-execução).

Fixe uma versão ou escolha outro destino de instalação com variáveis de ambiente:

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_VERSION=vX.Y.Z bash
```

Substitua `vX.Y.Z` pela tag da versão que você quer instalar.

```sh
curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | MJOLNIR_INSTALL_DIR="$HOME/bin" bash
```

`MJOLNIR_INSTALL_DIR` tem precedência sobre a variável compatível `INSTALL_DIR`. O script também aceita `MJOLNIR_GITHUB_OWNER` para outro proprietário das versões, `GITHUB_TOKEN` para solicitações autenticadas à API do GitHub e `PROFILE` para selecionar o perfil do shell que ele pode atualizar.

Execute o instalador novamente para atualizar ou reparar uma instalação. O cache de somas de verificação dele evita baixar de novo um arquivo que não mudou.

## Migrar de uma versão em Rust

As versões até a v3.1.0 eram compiladas a partir do código-fonte original do Mjolnir em Rust. Todas as versões posteriores são o build em Go: o mesmo `mj`, o mesmo daemon e os mesmos workers, lendo a mesma configuração e os mesmos dados, publicados com os mesmos nomes de arquivo e de pacote para Linux, macOS e Windows.

Um `mj` em Rust instalado não precisa de nenhuma ação. A verificação de atualização habitual dele (consulte [Manter o Mjolnir atualizado](#manter-o-mjolnir-atualizado)) encontra a próxima versão e pergunta `Upgrade now? [Y/n]`, como para qualquer outra versão; responder `y` instala o build em Go no lugar e reinicia nele. Isso vale igualmente para as instalações pelo instalador de versões, pelo npm e pelo Homebrew. O novo `mj` substitui o daemon em execução, as sessões continuam em execução, e o worker de cada sessão passa para o novo build assim que a sessão fica ociosa.

**A migração é só de ida.** O build em Go faz upgrade do armazenamento quando o daemon dele o abre pela primeira vez, e um `mj` em Rust não consegue mais abrir esse armazenamento depois disso. Um `mj` em Rust que o encontre, seja porque ficou aberto em outro terminal, seja porque foi instalado de novo por cima, o recusa (`Mjolnir database schema 189 requires at least build schema 189 ...; this build supports 188`) e é encerrado; o daemon em Go e as sessões dele continuam em execução. Faça backup do diretório de dados antes do upgrade se você talvez queira voltar a uma versão em Rust.

Duas coisas que existiam para o build em Rust deixaram de existir:

- **O Cargo não é mais um canal de instalação.** Nenhuma versão nova é publicada no crates.io, portanto um `mj` instalado com o Cargo fica na última versão dele e nunca recebe uma oferta de atualização. Instale com o instalador de versões, o npm ou o Homebrew e remova os antigos `mj`, `mj-worker` e `mj-voice-worker` do diretório de binários do Cargo (normalmente `~/.cargo/bin`) para que eles não ocultem os novos no `PATH`.
- **Não há escolha de build.** A v3.1.0 oferecia o build em Go para Linux ao lado do build em Rust, escolhido em **Configurações → Avançado → Implementação** (`advanced.implementation` em `config.toml`) ou com `MJOLNIR_IMPLEMENTATION=go` para o instalador. As duas opções deixaram de existir: a configuração não aparece mais, e um valor deixado em `config.toml` ou na linha de comando do instalador é ignorado. Uma instalação em Go da v3.1.0 faz upgrade como qualquer outra.

No modo de daemon em contêiner (`daemon.runtime = "podman"` ou `"docker"`), o daemon executa a imagem de contêiner da versão, que é o build em Go da mesma versão do `mj` que o inicia.

## Windows nativo (prévia)

Cada versão também publica `brokk-mjolnir-<tag>-x86_64-pc-windows-msvc.zip`,
com `mj.exe`, `mj-voice-worker.exe` e os mesmos workers de sessão Linux
estáticos para x86_64 e ARM64. O build x64 também é executado no Windows on ARM
por emulação. Instale-o pelo PowerShell:

```powershell
irm https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.ps1 | iex
```

O instalador exige o arquivo de soma de verificação SHA-256 da versão e instala
em `%LOCALAPPDATA%\Programs\Mjolnir\bin` para o usuário atual, adicionando esse
diretório ao `Path` do usuário, a menos que `MJOLNIR_NO_MODIFY_PATH` esteja
definida. `MJOLNIR_INSTALL_DIR` e `MJOLNIR_VERSION` funcionam como no
`install.sh`. Executá-lo novamente substitui os arquivos instalados, incluindo um
`mj.exe` em execução.

O pacote da prévia traz apenas workers de sessão Linux, portanto as sessões são
executadas em destinos de contêiner ou SSH. As sessões bare locais não estão
disponíveis. O destino `podman` integrado funciona com uma máquina Podman, por
exemplo a partir do Podman Desktop; consulte
[Windows nativo](/pt-br/podman/#windows-nativo). O destino `docker` integrado
funciona com o mecanismo Linux do Docker Desktop; consulte
[Windows nativo](/pt-br/docker/#windows-nativo).

## Homebrew

```sh
brew tap brokkai/tap
brew trust brokkai/tap
brew install --formula brokkai/tap/mjolnir
```

Escreva o nome completo da fórmula. Um simples `brew install mjolnir` instala um cask do Homebrew de mesmo nome, não relacionado e descontinuado, em vez do `mj`. As versões recentes do Homebrew se recusam a carregar fórmulas de um tap até que você confie nele; é isso que `brew trust` faz. A fórmula instala o mesmo pacote de versão no `libexec` do Homebrew e coloca apenas o `mj` no `PATH`.

## Manter o Mjolnir atualizado

A cada inicialização interativa, antes de iniciar o daemon, o `mj` pergunta ao canal pelo qual foi instalado se existe uma versão mais recente. Se existir, o mj informa o que encontrou e pergunta `Upgrade now? [Y/n]` antes de alterar qualquer coisa. Responder `y` executa o upgrade para o seu método de instalação e reinicia o mj na nova versão:

- Instalações pelo instalador de versões no Linux, no macOS e no Windows: baixam o arquivo da versão, verificam o arquivo de soma de verificação SHA-256 dele, atualizam a CLI e os binários auxiliares incluídos e reiniciam o mj.
- Instalações pelo npm: o mj executa `npm install -g @brokkai/mjolnir@latest` para que o npm continue sendo o dono de `node_modules`. As execuções com `npx` são efêmeras, portanto o mj apenas exibe o comando.
- Instalações pelo Homebrew: o mj executa `brew update` (para que o índice local de fórmulas fique sabendo da versão) e depois `brew upgrade --formula brokkai/tap/mjolnir` (o nome simples `mjolnir` é um cask do Homebrew não relacionado).

Um `mj` de uma versão em Rust (v3.1.0 ou anterior) chega ao build em Go por essa mesma verificação; consulte [Migrar de uma versão em Rust](#migrar-de-uma-versão-em-rust). Uma versão mais recente que não tem o arquivo para a sua plataforma é informada como uma verificação de atualização com falha, e o `mj` inicia como está.

Quando o `mj` encontra o daemon executando um build diferente, ele só substitui o daemon se o próprio build for mais recente: uma versão posterior ou, dentro de uma mesma versão, um build de um commit posterior ou, para o mesmo commit, aquele cujo executável foi instalado por último. Um `mj` mais antigo, como uma cópia desatualizada que aparece antes no `PATH`, usa o daemon mais recente e avisa isso. Quando o `mj` não consegue determinar qual build é mais recente, ele também mantém o daemon em execução e avisa isso; nesse caso, `mj daemon restart` o substitui.

A verificação contata o endpoint do próprio canal — GitHub Releases, o registro do npm ou o tap do Homebrew no GitHub — e é totalmente ignorada para comandos não interativos, builds de desenvolvimento ou quando `MJOLNIR_NO_UPDATE_CHECK` está definida. Defina essa variável para desativar por completo as verificações automáticas de atualização.

O `mj update` executa o mesmo upgrade sem perguntar, para um script ou outro programa: ele instala a versão mais recente para o seu método de instalação e termina, sem reiniciar nada. O próximo comando `mj` que se conectar substitui o daemon em execução. Em uma execução com `npx`, ele imprime o comando a executar, e em um build de desenvolvimento não altera nada. O `mj update --json` imprime um único objeto JSON em vez de uma frase: `outcome` (`up_to_date`, `updated`, `manual` ou `development_build`), `current` e, quando há uma versão mais recente, `latest` e, para `manual`, o `command`. O [aplicativo para desktop](/pt-br/desktop/) o executa a cada hora, de modo que um `mj` usado apenas pelo aplicativo continue atualizado. Como você o pede pelo nome, o `mj update` é executado mesmo quando `MJOLNIR_NO_UPDATE_CHECK` está definida.

## npm ou npx

O pacote npm exige o Node.js 18 ou mais recente e é compatível com macOS e com Linux baseado em glibc em x86_64 e ARM64. Um ambiente Linux do WSL2 é compatível quando atende a esses requisitos.

Instale-o globalmente:

```sh
npm install -g @brokkai/mjolnir
```

Ou execute-o sem uma instalação global:

```sh
npx -y @brokkai/mjolnir
```

O pacote inclui o pacote nativo para a plataforma selecionada; ele não baixa um binário na primeira inicialização. O Windows nativo não é um destino do npm.

## Compilar a partir do código-fonte

O Mjolnir é escrito em Go. Para compilá-lo, são necessários o Git, o Python 3 e o Go; `go/go.mod` indica a versão do Go, e um Go mais antigo baixa esse toolchain sozinho. Clone o repositório e compile o `mj` e o worker de sessão para esta máquina:

```sh
git clone https://github.com/BrokkAi/mjolnir.git
cd mjolnir
go/scripts/build.sh
go/bin/mj --version
```

Use o script em vez de um simples `go build`: ele grava a identidade do build nos dois programas, e o `mj` recusa um worker sem essa marca. O resultado em `go/bin` é um build de desenvolvimento. Ele se recusa a iniciar, substituir, parar ou migrar o daemon e o armazenamento do Mjolnir que você tem instalado, portanto dê a ele uma instância própria:

```sh
go/bin/mj --instance dev
```

`go/bin/mj-worker` executa as sessões bare locais. Os destinos de contêiner e remotos precisam, ao lado do `mj`, de um worker Linux para a arquitetura do destino, chamado `mj-worker-<target-triple>`. O módulo Go é Go puro, portanto faz compilação cruzada a partir de qualquer host:

```sh
GOOS=linux GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=go/bin/linux-arm64 go/scripts/build.sh
cp go/bin/linux-arm64/mj-worker go/bin/mj-worker-aarch64-unknown-linux-musl
```

Para destinos x86_64, use `GOARCH=amd64` e o nome `mj-worker-x86_64-unknown-linux-musl`. A [referência de configuração](/pt-br/configuration/#substituições-de-processo-e-de-caminho) cobre as substituições do caminho do worker e dos downloads verificados.

O auxiliar de ditado é um módulo separado e a única parte que precisa de um compilador C:

```sh
go -C go/voice-worker build -o ../bin/mj-voice-worker .
```

Ele carrega a biblioteca de áudio do sistema em tempo de execução, portanto nenhum cabeçalho de desenvolvimento de áudio é necessário para compilá-lo.

Os arquivos das versões são gerados por `go/scripts/package-release.sh`, que empacota os programas acima para o sistema operacional em que é executado.

## Verificar a instalação

```sh
mj --version
mj doctor
```

O `mj doctor` verifica o controlador, a configuração, as credenciais dos harness, os destinos e os workers necessários. Resolva os erros informados antes de iniciar uma sessão; o [guia de solução de problemas](/pt-br/troubleshooting/) explica as falhas comuns.

## Primeira execução

O Mjolnir executa um agente de código e pode instalar a própria cópia dele, em
uma versão fixada, quando você entra. Escolha **Configurar um agente gerenciado**
na tela de boas-vindas ou em Configurações → Perfis de agente; o Mjolnir cria o
perfil e abre o login. Se você já tem um agente instalado e conectado,
**Detectar perfis** o encontra. O DSH e o MiniMax Code não têm login no Mjolnir,
então cada um precisa da própria chave de API: `DEEPSEEK_API_KEY` ou
`MINIMAX_API_KEY`. Exporte-a antes de iniciar o `mj` ou deixe-a sem definir, e a
configuração gerenciada pede a chave e a salva em `secrets.toml`, ao lado de
`config.toml`. Depois, vá para um diretório de projeto e execute `mj`:

```sh
cd path/to/your/repository
mj
```

O primeiro `mj` interativo descobre automaticamente os agentes instalados, as chaves de API sem login exportadas para ele e o repositório GitHub atual, e cada execução posterior de `mj` sem argumentos adiciona perfis para os agentes recém-instalados; `mj go`, `mj workspaces` e a reexecução após um upgrade não fazem isso. Uma breve tela de boas-vindas informa os erros de pré-requisitos, e as imagens de contêiner são baixadas em segundo plano. Use **Detectar perfis** em Configurações para executar a descoberta de agentes novamente. O `mj go` é um atalho para depois: ele memoriza a configuração de cada pasta e volta à última conversa dessa pasta. O [início rápido](/pt-br/quickstart/) percorre a primeira sessão. Para uma configuração autônoma ou avançada, consulte [configuração](/pt-br/configuration/), [perfis](/pt-br/profiles/), [destinos](/pt-br/targets/) e a [referência da CLI](/pt-br/cli-reference/) completa.

## Desinstalar

Pare primeiro as suas sessões e o daemon; `mj daemon stop` sozinho deixa os workers de sessão em execução. O [início rápido](/pt-br/quickstart/#parar-e-desinstalar) lista o que cada forma de parar deixa em execução e quais arquivos e diretórios remover.
