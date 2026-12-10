---
title: "Máquinas SSH: ambientes de execução bare e de contêiner"
description: "Configurar e verificar máquinas SSH e os ambientes de execução bare e de contêiner executados nelas."
sourceHash: "29627adfc015"
---

Uma máquina SSH é um host remoto em `[machines.<id>]` com `kind = "ssh"`.
Quatro ambientes de execução podem ser executados nela:

- `bare` — usa um diretório de projeto Git existente na máquina remota.
  **Criar uma cópia de trabalho isolada** escolhe um clone específico da sessão em
  `.mj/clones/<session-id>` em vez de usar diretamente o diretório selecionado.
- `podman` — inicia um contêiner sem root em uma máquina Linux remota
  (o mesmo modelo usado nesta máquina, apenas acessado via SSH) e executa a
  sessão dentro dele.
- `docker` — usa o daemon Docker Linux do host remoto; consulte
  [Docker para o Mjolnir](/pt-br/docker/).
- `apple-container` — executa o ambiente de execução de contêineres Linux da Apple
  em um Mac com Apple silicon; consulte [Apple container](/pt-br/apple-container/).

Os quatro chamam a CLI `ssh` local em vez de usar uma biblioteca SSH.

## Compartilhar conexões por host

Provisionar uma sessão executa de 15 a 25 comandos `ssh` e `scp` no mesmo
host, e cada sessão conectada mantém mais um processo `ssh` aberto para o relay
dela. No unix, o Mjolnir executa esses comandos como sessões em um pequeno número
de conexões compartilhadas e já autenticadas (“masters”), em vez de deixar cada
comando pagar pelo próprio handshake.

Um `sshd` limita as sessões em uma conexão com `MaxSessions` (valor original
10; alguns hosts o aumentam para 64 ou 200). O Mjolnir não conta as sessões nem
tenta adivinhar esse número, porque é o servidor que o decide, e outros processos
que compartilham os mesmos sockets de controle (um daemon sobreposto durante um
upgrade, o `mj doctor`, o preenchimento com Tab) usam sessões que o Mjolnir não
consegue ver. Ele registra apenas quais masters abriu para um host e se cada um
está ativo.

A alocação é um percurso. Um comando começa no master que iniciou mais
recentemente uma sessão para esse host (um host começa com o master 0) e, quando o
`sshd` recusa a sessão do comando, o Mjolnir executa imediatamente o mesmo comando
no próximo master que ainda não tentou para esse comando, dando a volta pelos
masters existentes. Somente quando o comando já tentou todos os masters é que ele
abre um novo. O comando recusado nunca começou, portanto executá-lo novamente é
seguro, e o percurso encerra a nova tentativa sem atraso nem tentativa gasta. O
master inicial é apenas uma sugestão: um master desatualizado custa algumas recusas
extras e nunca uma falha. Outros processos encontram os mesmos masters pelos nomes
dos sockets deles, portanto percorrem da mesma forma.

Um master que o Mjolnir acabou de abrir precisa aceitar uma sessão antes que
qualquer outra coisa o use, portanto o Mjolnir executa `true` nele primeiro,
enquanto os bloqueios de abertura estão mantidos. Um servidor que recusa até essa
sessão não permite nenhuma sessão compartilhada (`MaxSessions 0` em
`sshd_config`). O Mjolnir então fecha o master e faz o comando falhar com um erro
que nomeia o host e a configuração, em vez de abrir masters um após o outro ou de
se conectar diretamente. Para prosseguir, defina `MaxSessions` como 1 ou mais nesse
host, ou defina `MJ_SSH_CONTROL_MASTER=off` para dar a cada comando a própria
conexão. A antiga configuração `MJ_SSH_SESSIONS_PER_CONNECTION` é ignorada.

### O marcador de início

Todo comando remoto que o Mjolnir envia via `ssh`, em um master compartilhado ou
na própria conexão, começa imprimindo a linha `MJOLNIR-SSH-SESSION-STARTED` no
stdout (`printf '%s\n' '...'; <command>`, como uma linha de comando para o shell
de login da conta). O Mjolnir remove essa linha antes que qualquer chamador veja a
saída e a trata como prova de que o comando começou. Uma sessão cujo stdout
terminou sem um único byte nunca iniciou o comando dela, e uma recusa (código de
saída 255 com o stderr de uma recusa por `MaxSessions` ou anterior à autenticação)
é então apenas uma recusa. Uma sessão que imprimiu qualquer coisa, incluindo o
marcador, nunca é repetida, mesmo que depois termine com 255 porque a conexão caiu:
ela pode já ter alterado algo. A única incerteza restante é uma conexão que cai
depois que o shell remoto imprimiu o marcador, mas antes que o marcador chegasse ao
Mjolnir; esse comando é tratado como nunca iniciado.

Um comando que transmite a entrada do chamador (um upload pela entrada padrão, um
ponto de controle, um relay no nó) não lê essa entrada nem grava nenhuma parte dela
no `ssh` até que o marcador chegue. Assim, uma sessão recusada não perde nada dela,
e o Mjolnir executa o comando novamente com a mesma entrada. Isso exige um host
cujo shell de login consiga executar a linha de comando que o Mjolnir já envia; um
host que executa apenas um comando forçado e nunca executa a linha reteria a
entrada transmitida até o `ssh` terminar.

Os seguintes não trazem o marcador e mantêm a regra antiga (a recusa é avaliada
apenas pelo código de saída e pelo stderr): `scp`; `ssh -O check` e o abridor de
masters (`-f -N`), que não executam nenhum comando remoto; o preenchimento remoto
com Tab; e o wrapper de shell que o `mj move` passa para `rsync --rsh`, porque o
rsync lê o stdout desse `ssh` como o próprio protocolo. O `mj move` executa o rsync
inteiro novamente quando as mensagens do `ssh` que o rsync repassa no stderr
mostram uma recusa: uma transferência é idempotente e é retomada a partir dos
arquivos parciais, e a próxima tentativa passa para o próximo master (ou espera, no
caso de uma recusa anterior à autenticação), como qualquer outro comando.

O Mjolnir abre cada master explicitamente com `ssh -f -N -o ControlMaster=yes
-o BatchMode=yes -o ControlPersist=60` e o confirma com `ssh -O check`.
Todos os outros comandos são então executados com `ControlMaster=no`, o
`ControlPath` do master e `ProxyCommand=false`. Essa combinação só pode usar o
master: se o master não existir mais, o comando falha imediatamente com o código de
saída 255 em vez de abrir silenciosamente a própria conexão. O Mjolnir então
verifica o master novamente, reabre-o e tenta o comando outra vez. Se um master não
puder ser aberto de forma alguma, o comando falha com um erro que nomeia o host e
cita a mensagem do próprio `ssh`. Um master termina 60 segundos depois que a última
sessão dele é fechada, portanto os processos `ssh` podem sobreviver ao daemon por
esse tempo.

Os sockets de controle ficam em `$XDG_RUNTIME_DIR/mjolnir/<instance>/` quando essa
variável está definida e, caso contrário, em `<data dir>/ssh/`. `<instance>` é
`default` para a instância padrão, o nome no caso de `--instance` e um hash de 16
caracteres do diretório de dados quando apenas `MJ_DATA_DIR` está definido.
Cada instância tem o próprio diretório, portanto dois daemons nunca compartilham um master. Um socket se chama `<hash>-<shard>`, em que o
hash cobre o endereço SSH e os seus `extra_args`, e o número do shard conta os
masters desse host a partir de 0. Um arquivo `<hash>-<shard>.lock` ao lado de cada
socket faz os processos da mesma instância (por exemplo, o daemon antigo e o novo
durante uma reinicialização) se revezarem para verificar e abrir esse master, de
modo que nunca abrem dois. O caminho do socket é o valor de uma opção do `ssh`, que
o `ssh` divide nos espaços em branco, portanto um caminho que contém um espaço ou
`%` é colocado entre aspas e escapado para o próprio analisador do `ssh`: o macOS
guarda os dados em `~/Library/Application Support/mjolnir`, e esse espaço, caso
contrário, terminaria a opção antes da hora e faria o `ssh` recusar a linha de
comando inteira. O Mjolnir cria o diretório com o modo
`0700`. Se não conseguir, ou se o caminho do socket for longo demais para um
endereço de socket unix, cada comando abre a própria conexão. Os comandos que
compartilham um master também compartilham a sorte dele: se a conexão subjacente
cair, todas as sessões nela falham ao mesmo tempo.

Dois tipos de comando só *reutilizam* um master e nunca criam um: as sondagens de
validação do destino (incluindo a sondagem de conectividade do `mj doctor`) e o
preenchimento remoto com Tab. Eles definem um `ConnectTimeout` curto e um keepalive
que tolera uma única falha, para falhar rapidamente em vez de travar a interface, e
um master com essas configurações derrubaria todas as sessões posteriores nele
depois de uma pausa de alguns segundos. Eles trazem `ControlMaster=no` e o caminho
de um master, portanto se juntam a ele quando está ativo e, caso contrário, abrem a
própria conexão direta. Uma sondagem percorre os masters como qualquer outro
comando: o `mj doctor` e o preenchimento com Tab começam no master 0 no próprio
processo e, quando o servidor recusa a sondagem porque o master está cheio, a
próxima tentativa experimenta o socket do próximo master, juntando-se a ele se
algum processo o abriu e conectando-se diretamente caso contrário. Uma sondagem
nunca abre um master.

Toda recusa acontece antes que o comando remoto comece, portanto o Mjolnir executa
o comando novamente. As regras dependem do que a recusa diz:

- Uma sessão que o `sshd` recusa em um master (`MaxSessions`) passa imediatamente
  para o próximo master, sem espera e sem gastar tentativas. Ela é registrada no log
  apenas no nível debug. Se um comando não tem master compartilhado pelo qual passar
  (os seus próprios `extra_args` configuram o compartilhamento), ele tenta até três
  vezes com um atraso crescente e depois registra um aviso que menciona
  “refused another session on a shared connection (MaxSessions)”.
- Uma conexão fechada antes da autenticação (`MaxStartups`) significa que o `sshd`
  está ativo e pedindo ao cliente que volte mais tarde. O Mjolnir espera e tenta
  novamente no mesmo master (que ele verifica primeiro, já que o master pode ter
  morrido), com um atraso crescente e aleatório de até alguns segundos, até o
  comando entrar ou a operação ser cancelada ou atingir o próprio prazo. Cada nova
  tentativa é registrada como aviso e, quando um comando é recusado por mais de um
  minuto, o Mjolnir registra mais um aviso informando isso. Alguns caminhos internos
  não podem ser cancelados (por exemplo, parte da limpeza depois que uma sessão é
  destruída); eles param após três tentativas.

As leituras de Git do próprio dashboard para o cabeçalho da conversa, a sondagem de
capacidade e a conexão de relay com o worker de cada sessão tentam novamente da
mesma forma, assim como os comandos que transmitem a entrada do chamador. Um
comando que o daemon executa no nó dele é repetido no nó, onde a conexão existe: o
nó reserva a sessão, retém a entrada do daemon até o comando começar e o stderr
dele até o comando ter começado ou a saída dele ser classificada, e descarta o
stderr de uma tentativa recusada, de modo que o daemon vê uma única execução. Preparar essa
sessão no nó (abrir o master dela) repete uma recusa anterior à autenticação até
ter sucesso ou até o daemon cancelar o fluxo.

Se os `extra_args` do destino já definem `ControlMaster`, `ControlPath` ou
`-S`, o Mjolnir não adiciona nenhuma opção de compartilhamento para esse destino e
deixa o compartilhamento por sua conta. Um jump host `-J` em `extra_args` é usado
quando um master é aberto. Para desativar o compartilhamento por completo, defina
`MJ_SSH_CONTROL_MASTER=0` (`off`, `false` e `no` também funcionam) no ambiente do
daemon; cada comando passa então a abrir a própria conexão. O compartilhamento
existe apenas no unix; o OpenSSH do Windows não o implementa.

## Simultaneidade de conexões

O Mjolnir não impõe, no lado do cliente, um limite de comandos ou conexões SSH
simultâneos. No Unix, os comandos normalmente usam canais em uma conexão OpenSSH
compartilhada; somente a abertura de uma conexão faz autenticação e conta para o
`MaxStartups` do `sshd` remoto. Quando um servidor recusa uma conexão antes da
autenticação, o Mjolnir reconhece a recusa e repete a invocação até ela entrar ou a operação ser cancelada, porque o comando remoto nunca foi executado. Os comandos em plataformas sem
compartilhamento de conexões abrem a própria conexão e usam a mesma repetição após
recusa.

## Pré-requisitos que você configura manualmente

- **SSH baseado em chaves que funcione de forma não interativa.** O Mjolnir executa
  o `ssh` sem pseudoterminal e não pede senha nem frase secreta, portanto o usuário
  do destino precisa já aceitar a sua chave sem interação (uma chave desbloqueada, o
  `ssh-agent` ou uma chave sem frase secreta).

  É o daemon que executa o `ssh`, não o cliente, portanto ele precisa alcançar o
  agente. Um cliente local envia o `SSH_AUTH_SOCK` atual dele com cada solicitação
  de API, e o daemon o usa enquanto ele for um socket ativo pertencente a este
  usuário; assim, um agente iniciado depois do daemon é detectado sem
  reinicialização. Um daemon que inicia antes de existir qualquer agente (no login,
  por exemplo) ainda precisa de um caminho que não mude: dê ao agente um socket
  estável, como o `ssh-agent.socket` do systemd
  (`$XDG_RUNTIME_DIR/ssh-agent.socket`), ou reinicie o daemon uma vez a partir de um
  shell que tenha o agente. Um daemon em outro host (um daemon colocado via SSH ou
  um daemon em contêiner) usa o agente do próprio host, não o do cliente.
- **Uma política de chaves de host escolhida por você.** Por padrão, o Mjolnir passa
  `-o StrictHostKeyChecking=accept-new`: o `ssh` confia em uma chave de host que
  nunca viu e a registra em `known_hosts`, e recusa uma chave que mudou.
  Fora isso, o Mjolnir não gerencia o `known_hosts`. Para exigir que a chave já
  esteja em `known_hosts`, adicione a opção aos `extra_args` da máquina:

  ```toml
  [machines.builder]
  kind = "ssh"
  host = "builder"
  extra_args = ["-o", "StrictHostKeyChecking=yes"]
  ```

  O OpenSSH usa o primeiro valor que vê para uma opção, e o Mjolnir coloca os
  `extra_args` antes dos próprios padrões, portanto essa configuração prevalece. O
  mesmo vale para `UserKnownHostsFile` e qualquer outra opção. Definir
  `StrictHostKeyChecking yes` em `~/.ssh/config` não basta: as opções na linha de
  comando substituem o arquivo de configuração. Adicione primeiro a chave do host,
  por exemplo com `ssh-keyscan <host> >> ~/.ssh/known_hosts`, depois de conferir a
  impressão digital da chave.
- Para um ambiente de execução bare: **um projeto Git remoto existente com um `HEAD` válido.** O
  usuário SSH precisa conseguir criar `.mj/clones/` dentro do repositório quando
  **Criar uma cópia de trabalho isolada** está selecionado. As alterações sem commit
  na origem não são copiadas para esse clone.
- Para um ambiente de execução Podman: **o Podman sem root no host Linux remoto**,
  atendendo às mesmas pós-condições que o Mjolnir espera localmente. Consulte
  [Podman para o Mjolnir](/pt-br/podman/) — o host remoto precisa do Podman 4.0 ou
  mais recente e da mesma configuração de namespaces de usuário sem root de um host
  Podman local.
- Para um ambiente de execução Apple container: **o pacote `container` assinado da
  Apple, o macOS 26 ou mais recente e Apple silicon**. Siga as [instruções oficiais
  de instalação](https://github.com/apple/container#initial-install) no Mac.
  O Mjolnir inicia o serviço e instala o kernel padrão, se necessário, na
  inicialização. O Mjolnir executa o `container` com o `PATH` do sistema do Mac,
  definido em `/etc/paths`, que inclui `/usr/local/bin`, onde o pacote o instala,
  portanto a conta SSH não precisa de nenhuma configuração de shell. O Mjolnir
  verifica esses mesmos comandos antes de oferecer ou iniciar o ambiente de
  execução.

## Configuração de máquinas e ambientes de execução

O host SSH é uma entrada `[machines.<id>]`, e cada ambiente de execução nele nomeia
essa máquina. As sessões são executadas em ambientes de execução, portanto uma
máquina sem ambiente de execução não é oferecida como destino de sessão.

Você não precisa escrever os ambientes de execução por conta própria. Sempre que o
`mj` inicia e sempre que você abre o seletor de nova sessão ou de retomada, o
Mjolnir pergunta a cada máquina o que ela consegue executar, com uma chamada SSH
por máquina que executa todas as verificações e se desconecta, e adiciona cada
ambiente de execução que ela passou a executar: um ambiente de execução `bare` com o
nome da máquina quando o host é Linux ou macOS em x86_64 ou arm64,
`<machine>-podman` e `<machine>-docker` para cada mecanismo que passa na mesma
verificação feita na inicialização, e `<machine>-apple-container` quando a máquina é
um macOS 26 ou mais recente com Apple silicon e uma instalação funcional do Apple
container. Isso abrange máquinas que já têm ambientes de execução, portanto o
Docker instalado depois em um host que você já usa aparece sem nenhuma configuração. Configurações › Ambientes de execução › Detectar ambientes de execução faz a verificação sob demanda. Um
ambiente de execução cuja máquina não respondeu, ou cujo mecanismo parou de
funcionar, fica fora dos seletores e é mencionado abaixo da lista com o motivo. Uma
máquina que responde sem nada utilizável, ou que não responde, não mantém nenhum
ambiente de execução; Configurações › Máquinas, o seletor de nova sessão e o
`mj doctor` dizem o motivo, com a correção. Para manter configurado um ambiente de
execução que você não quer, defina `enabled = false` nele (ou desmarque Ativado em
Configurações › Ambientes de execução): a detecção nunca adiciona um tipo que a
máquina já tem configurado. Para deixar de usar um host por completo, remova a
máquina.

As chaves da máquina são:

| Chave | Obrigatória | Observações |
| --- | --- | --- |
| `kind` | sim | `ssh`. |
| `host` | sim | Endereço SSH: nome de host, IP ou um alias da sua configuração SSH. |
| `user` | não | Usuário de login SSH; omita para usar a sua configuração SSH / o padrão. |
| `identity_file` | não | Caminho para a chave privada. |
| `extra_args` | não | Argumentos extras para cada invocação do `ssh` para esta máquina. Eles vêm antes das opções do próprio Mjolnir, portanto substituem os padrões do Mjolnir. |
| `workspace_prefix` | não | Caminho de ciclo de vida por sessão registrado para limpeza como `<prefix>/<session-id>`. Ele não seleciona nem realoca o projeto Git. O padrão é `.local/share/hel/workspaces`, relativo ao diretório home de login. |

Um ambiente de execução `bare` na máquina também aceita:

| Chave | Obrigatória | Observações |
| --- | --- | --- |
| `permissions` | não | `guardian` (o padrão) preserva as aprovações configuradas do harness; `yolo` executa sem restrições. |

As aprovações do guardião são compatíveis com Codex, Claude Code, Grok Build,
OpenCode e Muse Code. O Kimi não as oferece.

```toml
[machines.builder]
kind = "ssh"
host = "builder"
workspace_prefix = ".local/share/hel/workspaces"

[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

### Hosts macOS, incluindo Macs EC2

Use o Docker ou o Apple container para sessões em contêiner nesses hosts. Os
ambientes de execução Podman exigem um host Linux.

Um ambiente de execução bare via SSH pode ser executado diretamente em um Mac Intel
ou com Apple silicon. O controlador detecta o sistema operacional e a arquitetura
remotos e envia o worker da própria versão dele. Controladores Linux podem
gerenciar workers de Mac; os arquivos das versões incluem os dois workers de macOS
por arquitetura, e cada pacote npm de macOS inclui o worker da própria arquitetura.

Ative o Login Remoto (Remote Login) no Mac e configure o acesso SSH não interativo
por chave. Instale um Git funcional (incluindo as Xcode Command Line Tools, se usar
o Git da Apple), o curl e as ferramentas de que o seu projeto precisa. Os harness
baseados em Node reutilizam o Node.js 22 ou mais recente com npm e npx quando o
ambiente de login os fornece; a alternativa npm do DSH precisa do Node.js 24.9 ou
mais recente. Caso contrário, o worker baixa e verifica o Node.js fixado dele com o
curl. O Mjolnir verifica o ambiente de execução pelo shell de login da conta,
portanto a configuração de PATH do Homebrew deve ficar na configuração de login
desse shell, como `.zprofile` para o zsh. O worker usa o ambiente de login da conta
de destino e depois aplica as substituições de ambiente configuradas no perfil. Os
comandos do Apple container são executados por SSH não interativo com o `PATH` do
sistema do Mac, definido em `/etc/paths`,
portanto o `/usr/local/bin/container` do pacote oficial é encontrado sem nenhuma
configuração de shell.

```toml
[machines.mac]
kind = "ssh"
host = "my-mac"

[targets.mac]
kind = "bare"
machine = "mac"
permissions = "guardian"
```

Selecione um projeto Git existente no Mac ao iniciar uma sessão. Os espaços de
trabalho e os pontos de controle seguem o mesmo ciclo de vida SSH bare descrito
abaixo. Encerrar uma sessão não desliga o Mac nem para outras sessões.

Para Macs EC2, provisione você mesmo a instância e o Dedicated Host e depois use o
endereço SSH dela nesta configuração. O host continua existindo depois que as
sessões são encerradas. Esta configuração SSH não aloca nem libera hosts da AWS,
não instala o Xcode nem gerencia identidades de assinatura. Para hosts Podman Linux
no EC2, use `mj ec2 create`.

Ao desenvolver a partir do código-fonte, forneça um worker compilado a partir da
mesma revisão do código-fonte que o controlador. `MJ_WORKER_DIR` aceita
`mj-worker-aarch64-apple-darwin` ou `mj-worker-x86_64-apple-darwin`; o antigo
`mj-worker-universal-apple-darwin` combinado ainda é aceito como alternativa para
pacotes anteriores à separação por arquitetura. Compile um worker específico da
arquitetura em qualquer host, na mesma cópia de trabalho do controlador, com
`GOOS=darwin GOARCH=arm64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT=<dir> go/scripts/build.sh`
(`GOARCH=amd64` para um Mac Intel); copie `<dir>/mj-worker` com o nome
correspondente para esse diretório. Um controlador de uma versão publicada e um
worker de outra revisão não podem ser misturados.

### Como um projeto bare remoto é preparado

O assistente de nova sessão pede um diretório Git absoluto existente no host SSH.
O Mjolnir valida esse caminho remotamente; ele não clona um bundle configurado
nele.

**Criar uma cópia de trabalho isolada** vem marcado por padrão para uma cópia de
trabalho principal e desmarcado para uma árvore de trabalho vinculada existente;
você pode mudar qualquer uma das escolhas na revisão final. Quando marcado, o
Mjolnir cria um clone independente em `<repository>/.mj/clones/<session-id>` na
branch padrão. As alterações na cópia de trabalho de origem ficam lá. Quando
desmarcado, a sessão usa diretamente a cópia de trabalho selecionada.

Como a sessão trabalha em uma cópia de trabalho que pertence ao host, ela fica lá:
`mj move` e `mj resume` recusam um destino em outra máquina
(`this session's working tree lives on <host>; resume it there`). Trocar o perfil
no lugar funciona. Para continuar em outro lugar, faça push da branch da sessão e
inicie uma nova sessão a partir dela.

`workspace_prefix` é independente desse fluxo de projeto. Ele deriva um caminho de
ciclo de vida que pertence ao Mjolnir, registrado com o destino e removido durante a
desmontagem. Ele não controla o projeto selecionado, o local da árvore de trabalho
vinculada nem as raízes fixas do worker e dos perfis preparados. Um `~/` inicial é
tratado como relativo ao diretório home de login SSH; mantenha o padrão, a menos que
precise de outro namespace de limpeza.

Um ambiente de execução Podman sempre é executado sem restrições e não aceita
`permissions`. Ele aceita as mesmas chaves de contêiner que um ambiente de execução
Podman local (`image` e, opcionalmente, `platform`, `cpus`, `memory`,
`environment`, `pull_policy`, `workspace_storage`):

```toml
[targets.builder-podman]
kind = "podman"
machine = "builder"
```

## Verificar um destino

O `mj doctor` inclui uma verificação dedicada por ambiente de execução em uma
máquina SSH e uma verificação `machine.<id>` para uma máquina que não tem ambiente
de execução, dizendo o que a sondagem encontrou. Primeiro, ele sonda a conectividade
com `ssh -o BatchMode=yes <host> true`, e as mensagens de falha dele incluem o
comando exato para corrigir as causas comuns (`ssh-copy-id` para a autenticação por
chave, `ssh-keyscan` para uma chave de host não confiável). Para um ambiente de
execução Podman, ele então executa as mesmas sondagens do Podman que nesta máquina,
via SSH. Com `--smoke`, o Podman via SSH também recebe um teste descartável de
run/exec/remove; um ambiente de execução bare não tem teste de fumaça.

Você também sempre pode verificar manualmente a acessibilidade antes de confiar em
um destino:

```console
ssh <host> true
```

Se isso funcionar de forma não interativa, as invocações SSH do próprio Mjolnir
também devem funcionar.
