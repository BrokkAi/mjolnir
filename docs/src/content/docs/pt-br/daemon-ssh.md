---
title: Executar o daemon via SSH
description: Usar um dashboard nativo do Windows ou um navegador com um daemon do Mjolnir em um computador Linux.
sourceHash: "728236586e95"
---

O posicionamento via SSH permite executar o daemon do Mjolnir em um computador
Linux separado e usar o dashboard no terminal do seu desktop, incluindo o
`mj.exe` nativo no Windows. O computador Linux é dono das suas sessões, dos
workers, das configurações e das credenciais dos harness. O seu desktop se
conecta à conexão de controle dele por SSH. O navegador se conecta diretamente
ao visualizador web do computador Linux.

## Conectar o seu desktop

Instale o Mjolnir nos dois computadores seguindo as [instruções de
instalação](/pt-br/install/) de cada um. O cliente e o daemon precisam usar o
mesmo protocolo; builds diferentes podem se conectar quando os protocolos delas
coincidem.

Na primeira vez que você executa `mj` em um computador que nunca executou um
daemon, ele pergunta onde o daemon deve ser executado. Escolha a segunda
resposta e informe um endereço SSH (`user@host`, ou um Host da sua configuração
SSH). O Mjolnir se conecta a ele, inicia o daemon dele se necessário e salva a
tabela `[daemon]` abaixo somente depois que essa conexão funciona. Se não
conseguir se conectar, ele mostra o erro do SSH e pergunta novamente; você
pode voltar e, em vez disso, iniciar um daemon neste computador. O SSH já
precisa funcionar sem pedir senha. Pressione Ctrl-C para cancelar uma
tentativa de conexão. Em uma pergunta, Ctrl-C ou Ctrl-D sai sem escolher. Para
passar opções como `-i` ou uma porta, defina-as na sua configuração SSH ou em
`ssh_args` abaixo.

Para definir o posicionamento você mesmo, ou para alterá-lo depois, defina isto
na configuração do Mjolnir do seu desktop:

```toml
[daemon]
runtime = "ssh"
host = "linux-box"             # an SSH destination or ~/.ssh/config alias
instance = "remote-dev"        # optional; defaults to the client's instance (none: the remote's own)
ssh_args = []                  # for example ["-i", "C:/Users/me/.ssh/id_ed25519"]
remote_command = "mj"           # or the installed executable's absolute Linux path
```

Somente esta tabela de posicionamento pertence ao desktop. Todas as outras
configurações ficam na máquina do daemon; use o dashboard para editar as
configurações do daemon. Para manter uma configuração separada para
desenvolvimento, selecione a mesma instância nomeada em todas as invocações:

```console
mj --instance remote-dev daemon status
mj --instance remote-dev
```

O status mostra o host do daemon configurado e a instância remota, o arquivo de
configuração do cliente, as duas builds e as duas versões de protocolo. Ele
informa `same_source: true` quando as builds coincidem. Se os protocolos forem
diferentes, atualize o lado mais antigo pelo próprio canal de instalação dele.
O cliente SSH nunca instala nem substitui o daemon remoto.

O SSH precisa funcionar com autenticação por chave e com uma chave de host
confiável antes que o Mjolnir se conecte. Conecte-se primeiro com
`ssh linux-box` para verificar o acesso e a confiança no host. Use a sua
configuração SSH ou `ssh_args` para as opções de conexão. O Mjolnir executa
`remote_command` pelo shell de login do usuário remoto, portanto o perfil do
shell precisa colocar o `mj` instalado no PATH. Se não colocar, use um caminho
absoluto como `/home/me/.local/bin/mj`. A configuração remota precisa usar o
posicionamento no host ou em contêiner, em vez de encaminhar para outro daemon
via SSH.

## Projetos e configurações

Os caminhos de projeto se referem à máquina do daemon. Informe um caminho Linux
explícito ao iniciar uma sessão pela linha de comando:

```console
mj --instance remote-dev go --path /home/me/Projects/my-project
```

O seu diretório atual no Windows não é um caminho de projeto Linux. O dashboard
no terminal e o navegador são as interfaces de cliente remotas. O dashboard usa
o SSH para controlar o daemon. Os comandos da CLI `mj` que usam a API HTTP se
conectam diretamente ao visualizador, portanto o visualizador precisa estar
acessível a partir do computador cliente.

## Acessar o visualizador web

O SSH transporta a conexão de controle, não o tráfego HTTP do visualizador web.
Abra no navegador o URL do visualizador anunciado pelo daemon. O desktop
precisa conseguir acessar esse endereço diretamente.

No computador Linux, use uma detecção do Tailscale que funcione:

```toml
[phone]
tailscale_detect = true
```

Ou configure um endereço acessível e TLS, com os arquivos de certificado no
Linux:

```toml
[phone]
bind = "192.168.1.50:8080"
tls_cert = "/home/me/certs/viewer.crt"
tls_key = "/home/me/certs/viewer.key"
```

Consulte [Visualizador web](/pt-br/web-viewer/) para a configuração. Um endereço
de loopback anunciado, como `127.0.0.1`, ou um curinga, como `0.0.0.0`, produz
um erro dizendo para configurar o endereço do visualizador do daemon. As
conexões de controle podem funcionar enquanto o visualizador continua
inacessível. Um daemon remoto em contêiner não publica o visualizador dele
neste modo.

## Logins, importação, voz e imagens

**Configurações → Login** inicia o login do harness na máquina do daemon e
mostra o terminal dele em um painel do dashboard. Pressione **Ctrl+]** para
fechar o painel. Os retornos de chamada OAuth do navegador para `localhost` no
computador Linux podem não ser concluídos a partir do seu desktop. Os métodos
de colar código e de chave de API evitam esse retorno de chamada; os métodos
disponíveis dependem do harness. Quando a máquina do daemon não tem ambiente de
desktop, o login do Codex com o ChatGPT usa um código de dispositivo: o painel
mostra um endereço web e um código, e você conclui o login em um navegador em
qualquer computador.

**Importar** lê o histórico do seu harness no computador cliente e o envia ao
daemon. Escolha o caminho do projeto na máquina do daemon na caixa de diálogo
de importação, ou passe `--path` para `mj import`. Você pode cancelar enquanto
o histórico está sendo enviado. Depois que o daemon começa a registrar a
importação, o cancelamento deixa de estar disponível. O visualizador web não
oferece importação.

**Voz** grava o áudio no cliente e o envia ao daemon para transcrição com as
credenciais do daemon. **Colar imagem** envia a imagem ao daemon quando você a
cola em uma mensagem.

O trabalho do dashboard que lê o estado da máquina também é executado no
daemon. Isso inclui o preenchimento de caminhos, a descoberta de projetos e de
configurações, os testes de destino e a instalação do cache de compilação
`mbx`. O dashboard não precisa desses caminhos nem dessas ferramentas no
computador cliente.

## Builds de desenvolvimento

Para testar um cliente Windows compilado a partir do código-fonte com um daemon
compilado a partir do mesmo commit, compile os dois na cópia de trabalho do
computador Linux. O `mj` é Go puro, portanto o Linux também compila o cliente
Windows, e o Windows não precisa de ferramentas de compilação:

```bash
scripts/install.sh
GOOS=windows GOARCH=amd64 MJ_GO_OPTIMIZE=1 MJ_GO_PACKAGES=./cmd/mj \
  MJ_GO_OUTPUT="$PWD/go/bin/windows" go/scripts/build.sh
```

O primeiro comando instala a build Linux (consulte `CONTRIBUTING.md`). O
segundo grava `go/bin/windows/mj.exe`. Copie esse arquivo para o computador
Windows, por cima do `mj.exe` de uma instalação existente
(`%LOCALAPPDATA%\Programs\Mjolnir\bin` por padrão) ou em qualquer diretório no
PATH, configure o posicionamento SSH da instância selecionada e execute
`mj --instance remote-dev daemon status`: ele mostra o host configurado e as
duas builds, e informa `same_source: true` quando elas coincidem.
