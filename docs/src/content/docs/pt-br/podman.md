---
title: "Podman para o Mjolnir"
description: "Instalação do Podman sem root, pós-condições de verificação e correções para os destinos de contêiner do Mjolnir."
sourceHash: "49c9b93b066c"
---

Este é o contrato operacional para um host que executa destinos Podman do
Mjolnir. Para passar a tarefa a um agente de código, execute `mj doctor instructions --platform
linux` e `mj doctor --json` e depois entregue a página de instruções e a saída de
`mj doctor --json` ao agente de código. O host só está pronto quando todas as
pós-condições da seção Verificação abaixo passam: para o mesmo usuário sem
privilégios que vai executar o contêiner no Linux ou no WSL2.

O Mjolnir é compatível com o Podman sem root **4.0.0 ou mais recente**. O Podman 4 é
o mínimo porque o Mjolnir depende do comportamento de namespaces de usuário sem root
e das interfaces da CLI que ele sonda (`podman info`). O Podman 3.x não é um ambiente
de execução compatível com o Mjolnir.

## Plataformas

O Mjolnir executa o Podman sem root em hosts Linux, incluindo o WSL2 e hosts Linux
remotos acessados via SSH, e no Windows nativo por meio de uma máquina Podman
(consulte Windows nativo abaixo). Use um ambiente de execução Podman em uma máquina SSH para
executar o mecanismo dela diretamente ([SSH e SSH Podman](/pt-br/ssh/)). No macOS,
use o Docker ou o Apple container.

Os novos contêineres de sessão são executados com uid e gid `0:0` no mapeamento
sem root padrão do Podman. O uid 0 do contêiner corresponde à conta que executa o
Mjolnir, portanto os arquivos gravados em montagens bind do host pertencem a essa
conta. O Mjolnir define `HOME=/home/hel` ao criar esses contêineres, de acordo com o
diretório home configurado na imagem de referência. As credenciais e os perfis dos
harness continuam preparados em `/var/lib/hel/profiles/<session>`. Ele não remapeia
nem aplica chown às camadas da imagem. O shell de login root do Claude pode resolver
`HOME=/root` a partir da entrada root do passwd. O provisionamento armazena as
configurações herdadas do Git em `/home/hel/.gitconfig`. O arquivo
`GIT_CONFIG_GLOBAL` global da sessão do worker inclui esse caminho de forma absoluta,
portanto o Git vê as configurações nos dois contextos de shell, independentemente de
HOME. O Mjolnir armazena o caminho incluído junto com as configurações de
inicialização do worker, portanto ele é aplicado novamente quando um worker reinicia,
é retomado ou passa por upgrade.

Os contêineres parados criados por versões mais antigas mantêm o namespace de usuário
original, o usuário de imagem configurado e o HOME deles. O Mjolnir omite `--user`
nos comandos `podman exec` normais para que o Podman use esse usuário salvo do
contêiner ao retomá-los. As configurações herdadas do Git deles continuam na
configuração global do Git do usuário configurado. A configuração do worker deles
inclui `/home/hel/.gitconfig` pelo caminho absoluto, portanto o shell de login root
do Claude ainda consegue ler essas configurações. Somente os novos contêineres usam a
identidade root do mapeamento padrão.

## Windows nativo

No Windows nativo, o Podman executa os contêineres em uma máquina virtual, chamada
máquina Podman, que usa o WSL2. O destino `podman` integrado funciona com ela. Você
não precisa de uma máquina SSH nem de uma distribuição Linux própria.

1. Instale o [Podman Desktop](https://podman-desktop.io/) ou o Podman para Windows.
2. Crie e inicie uma máquina, no Podman Desktop ou com `podman machine init`
   e `podman machine start`.
3. Execute `mj doctor` e depois `mj doctor --smoke`. O segundo comando baixa a
   imagem de sessão para a máquina e executa um contêiner de teste.

O Mjolnir usa a conexão sem root da máquina, como
`podman-machine-default`, mesmo quando a máquina foi criada como rootful e sua
conexão padrão é `podman-machine-default-root`. Ele define
`CONTAINER_CONNECTION` nos comandos do Podman que executa e não altera nenhuma das
suas configurações do Podman. Para usar outra máquina, defina `CONTAINER_CONNECTION` com
a conexão sem root dessa máquina. Deixe `CONTAINER_HOST` sem definir: o Mjolnir
recusa um mecanismo que não consegue associar a uma máquina Podman deste computador.

Um diretório que você anexa a uma sessão é compartilhado com a máquina e montado
com cópia na gravação, de modo que as alterações feitas no contêiner não chegam à
pasta do Windows. O cache de clones Git (descrito mais adiante) fica no Windows,
em `.cache\mjolnir\git` dentro do seu perfil de usuário.

## Como o Mjolnir usa o Podman

Para um destino como:

```toml
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
```

O Mjolnir invoca a CLI `podman` como o usuário que executa o Mjolnir; ele não usa
`sudo` nem um socket compartilhado do Podman. Antes de cada sessão Podman e enquanto
o `mj doctor` avalia o Podman, o Mjolnir faz estas verificações rápidas do ambiente
de execução:

```console
podman --version
podman info --format json
```

A segunda verificação lê `host.security.rootless` e `host.idMappings.uidmap`. O
Mjolnir rejeita um mecanismo que informa `serviceIsRemote` porque o destino
registraria contêineres em outro host. A verificação prévia via SSH confere se o host
é Linux antes de executar os comandos do Podman.

Para uma sessão, o Mjolnir inicia um contêiner desanexado e rotulado a partir da
imagem configurada, usa `podman exec` para os comandos do worker, do Git, do harness
e de clonagem, e monta um volume nomeado dedicado em `/workspace/<session id>` e um
volume temporário privado separado, armazenado em disco, em `/tmp`. O diretório pai
`/workspace` continua na camada overlay gravável do contêiner; as sessões legadas
cujo espaço de trabalho registrado é `/workspace` mantêm esse local de montagem.
`/tmp` tem o modo 1777, e o conteúdo dele fica fora dos pontos de controle. Cada
sessão recebe um volume diferente, portanto compilações simultâneas nunca
compartilham um diretório target do Cargo. Ao parar, o Mjolnir primeiro salva e
verifica o ponto de controle, para exatamente esse contêiner e marca a sessão como
parada. Depois, ele remove o contêiner, os volumes do espaço de trabalho e temporário
e o snapshot do cache Git em uma operação supervisionada em segundo plano. Assim, uma
remoção lenta do armazenamento não mantém a sessão logicamente em execução, e a etapa
atual da limpeza continua visível. Nenhum serviço extra no host nem auxiliar
privilegiado é necessário para esse padrão.

Os upgrades do daemon se reconectam aos workers compatíveis e mantêm no lugar os
contêineres existentes, o armazenamento do espaço de trabalho, os arquivos
temporários e os caches de compilação. **Reiniciar o agente** reinicia o worker e o
harness dentro do mesmo contêiner, preservando o sistema de arquivos dele mesmo
quando a imagem configurada ou as configurações do contêiner mudaram. As novas
sessões usam a imagem configurada.

Escolha **Fazer upgrade do contêiner e reiniciar…** no menu da sessão, ou a
alternativa de upgrade na caixa de diálogo Reiniciar, para substituir explicitamente
um contêiner. A confirmação mostra a imagem atual e a imagem de destino. As montagens
independentes existentes do espaço de trabalho e do cache são reanexadas; elas nunca
são reconstruídas a partir de um ponto de controle. O estado na camada gravável do
contêiner, incluindo pacotes instalados manualmente, pode ser perdido. Um ponto de
controle não preserva o ambiente inteiro. O diário privado do worker e o estado do
harness são transferidos para que o trabalho aceito e o estado da conversa
sobrevivam.

Os upgrades solicitados durante o trabalho aguardam a reserva atômica de ociosidade
do worker. A solicitação pendente sobrevive à substituição do daemon e pode ser
cancelada antes que a substituição comece. O contêiner de origem parado é mantido
até que o worker substituto esteja pronto. Uma substituição que falha mantém o
armazenamento e a intenção durável de recuperação.

A operação é compatível com contêineres Podman/Docker próprios, locais e via SSH,
cujo espaço de trabalho fica em um volume gravável ou em uma montagem bind. Um espaço
de trabalho armazenado apenas na camada do contêiner, montagens de cópia na
gravação transitórias, contêineres filhos emprestados e configurações de mecanismo não
compatíveis produzem uma recusa de preservação antes que o worker seja parado. Em
particular, uma sessão Docker padrão, com o espaço de trabalho na camada do
contêiner, não pode usar esse caminho de upgrade. Os Apple containers não são
compatíveis. Os sandboxes Nitro (`kind = "nitro"`) são compatíveis: o disco raiz do
sandbox é substituído no lugar por um clone da nova imagem, os volumes do espaço de
trabalho e de `/tmp` dele são mantidos, e o disco raiz antigo fica no host até que o
novo worker esteja pronto. Não há alternativa destrutiva.

Visualize e coloque na fila pela CLI:

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

`workspace_storage` pode substituir essa política em um destino Podman:

```toml
# Default; this line can be omitted.
workspace_storage = { kind = "podman-volume" }

# Legacy workspace behavior: keep the workspace in the container writable layer.
workspace_storage = { kind = "container-layer" }
```

O modo de camada do contêiner existe por compatibilidade; `/tmp` continua recebendo
armazenamento temporário nativo. Ele faz o `podman rm` excluir toda a árvore do
espaço de trabalho e, por isso, pode deixar a limpeza lenta depois de compilações
grandes.

### Armazenamento opcional do espaço de trabalho gerenciado pelo host

Os hosts com exclusão rápida e nativa de datasets podem optar por um pequeno
protocolo de auxiliar. Por exemplo, o
[`mj-zfs-workspace-helper.sh`](https://github.com/BrokkAi/mjolnir/blob/master/examples/mj-zfs-workspace-helper.sh) do repositório
cria um dataset ZFS filho por sessão. Copie-o para um caminho do host que pertença ao
root, edite as raízes fixas de dataset e de montagem dele e conceda ao usuário do
Podman sudo sem senha apenas para esse comando auxiliar. Depois, configure o destino
com a raiz de montagem e o argv do auxiliar:

```toml
workspace_storage = { kind = "host-helper", root = "/mnt/nvme/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-zfs-workspace-helper"] }
```

O Mjolnir invoca `HELPER create RESOURCE`, `HELPER status RESOURCE` e
`HELPER destroy RESOURCE`. O exemplo valida o nome determinístico do recurso e
restringe todas as operações a raízes fixas; ele é um exemplo, não um componente
instalado. O diretório criado pelo auxiliar é montado como o espaço de trabalho
completo da sessão no caminho registrado dele, não como um cache compartilhado do
Cargo. O armazenamento temporário continua sendo um volume separado gerenciado pelo
Podman e não exige nenhuma alteração no auxiliar.

O padrão `pull_policy = "auto"` inicia uma sessão a partir da imagem que o host já
tem e só faz o pull quando o host não tem nenhuma cópia. Em vez de fazer o pull
durante uma inicialização, o daemon executa `podman pull` para cada imagem remota
`:latest` uma vez por hora e depois `podman image prune -f`, mantendo atualizadas as
tags móveis em cache e removendo as camadas órfãs. A primeira inicialização ainda
espera se a imagem não tiver sido baixada. As tags com versão e as locais continuam
em cache, e uma imagem fixada por digest nunca é substituída. Defina `pull_policy`
como `always`, `newer`, `missing` ou `never` para substituir essa inferência; `always`
e `newer` também fazem o pull durante a inicialização. A política `newer` do Podman
mantém uma imagem em cache quando o registro dela está temporariamente indisponível.
Além disso, `mj doctor --smoke` cria um contêiner descartável a partir da imagem
configurada, executa `true` nele e o remove. As sondagens rápidas do ambiente de
execução nunca fazem o pull de uma imagem; o pull acontece na atualização em segundo
plano do daemon ou durante o provisionamento, quando o host não tem cópia da imagem
ou quando o destino define uma política `always` ou `newer` explícita.

### Cache de clones Git

Para os bundles hospedados no GitHub, o Mjolnir mantém espelhos de objetos bare em
`~/.cache/mjolnir/git/mirrors` no host Podman. Uma inicialização atualiza o espelho,
cria um snapshot local específico da sessão em `~/.cache/mjolnir/git/sessions` e
monta apenas esse snapshot, como somente leitura, no contêiner. O clone normal então
o usa como referência de objetos Git, evitando downloads repetidos de objetos e
preservando o comportamento de checkout da imagem. Os arquivos de objetos Git são
imutáveis, portanto os snapshots locais podem compartilhá-los com hardlinks; não são
necessários reflinks do sistema de arquivos nem permissões do ZFS.

Inicializações simultâneas compartilham uma atualização de espelho que se sobreponha.
Cada inicialização fixa o próprio snapshot local antes de liberar o bloqueio do
espelho e, depois, gera de forma independente qualquer bundle com histórico limitado
e define as permissões do snapshot. Um bundle lento não bloqueia outras
inicializações, e a remoção de itens do cache não pode retirar objetos de um snapshot
que já está sendo preparado.

O cache é oportunista. A ausência do Git no host, problemas de autenticação ou uma
falha na preparação do cache produzem um aviso de inicialização e recorrem ao clone
comum dentro do contêiner. Uma primeira ausência no cache ainda baixa o espelho
completo; as inicializações posteriores buscam apenas as atualizações. O Mjolnir
remove os snapshots da sessão depois do contêiner ao qual pertencem e descarta os
espelhos não usados há 30 dias; depois aplica um limite flexível de 20 GiB, removendo
os menos usados recentemente. Os diretórios de cache são privados do usuário do
Podman porque podem reter objetos de repositórios privados. Você pode remover
`~/.cache/mjolnir/git/mirrors` enquanto nenhuma inicialização o estiver atualizando;
não remova o diretório `sessions` enquanto houver contêineres gerenciados em
execução.

`mj doctor --json` executa essas duas verificações somente quando existe um ambiente
de execução Podman local e depois verifica `podman image exists` para cada imagem configurada. `mj doctor --json --smoke` substitui essa verificação de presença
pelo teste completo e descartável de run/exec/remove, portanto automatiza as seções
3 e 4 de Verificação para cada imagem configurada.

Um ambiente de execução Podman em uma máquina SSH recebe as mesmas sondagens e o mesmo
teste de fumaça, cada um envolvido em uma chamada `ssh` não interativa ao host
configurado. Cada correção abaixo se aplica então a esse host remoto, como o usuário
com o qual o SSH faz login. As sondagens são executadas no `mj doctor` e quando você
testa o destino no painel Destinos do dashboard. Antes de cada sessão em uma máquina
SSH, o Mjolnir verifica apenas se o host responde via SSH e supõe que o Podman lá
continua como essas verificações o encontraram; portanto, execute `mj doctor`
novamente depois de alterar o Podman nesse host.

Esse ambiente de execução também recebe uma segunda verificação, `Host limits for target
<id>`, para os limites do host que causam falhas quando muitas sessões iniciam ao
mesmo tempo. Ela informa quantas chaves do kernel o usuário de login SSH tem em
relação à cota dele em `/proc/key-users`, porque cada contêiner ocupa um keyring de
sessão e o `podman run` falha com `crun: create keyring` quando a cota se esgota;
corrija isso no host aumentando `kernel.keys.maxkeys` e `kernel.keys.maxbytes` com o
sysctl. Ela também informa `fs.inotify.max_user_instances`, que limita as instâncias
de inotify que o único usuário de login pode ter para todos os contêineres sem root
ao mesmo tempo; abaixo do valor de frota do mj, 8192 (o padrão do Ubuntu é 128), ela
emite um aviso, porque os observadores de arquivos passam a falhar com
`Too many open files`. Aumente os dois com o sysctl; os hosts que o mj cria recebem
`/etc/sysctl.d/90-mj-limits.conf` do `mj ec2 create` ou do `mj ec2 tune`. Ela também
informa o valor de `MaxStartups` definido em `/etc/ssh/sshd_config` ou em um drop-in
legível, que limita quantas conexões não autenticadas o sshd aceita ao mesmo tempo;
aumente-o lá e recarregue o sshd se o provisionamento observar conexões descartadas.
O doctor lê os arquivos em vez de executar `sshd -T`, que exige root, portanto
informa quando um drop-in não pôde ser lido em vez de adivinhar o padrão do sshd.

Os destinos de sessão usam por padrão `ghcr.io/brokkai/mjolnir/session-base:latest`,
a imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os
harness de agente pré-instalados em versões fixadas. Use
`mj image build` para criar uma imagem por bundle a partir da receita mise do projeto.

Para o modo de daemon em contêiner, o Mjolnir publica `ghcr.io/brokkai/mjolnir/daemon`
para `linux/amd64` e `linux/arm64`. A branch master publica `:latest`, e cada versão
publica a própria tag de versão. Para criá-la a partir de uma cópia de trabalho,
execute:

```console
scripts/build-daemon-image.sh podman
```

Defina `[daemon] image` como `localhost/mjolnir/daemon:dev` para usar o build local.

## Instalar o Podman no modo sem root

Execute todos os comandos `podman` abaixo como o usuário normal do Mjolnir. Não os
prefixe com `sudo`.

### Debian e Ubuntu

No Debian 12 ou no Ubuntu 22.04 e mais recentes, instale o Podman e os binários
auxiliares do modo sem root com:

```console
sudo apt update
sudo apt install -y podman uidmap slirp4netns ca-certificates
```

Versões mais antigas das distribuições podem empacotar o Podman 3.x. O comando de
verificação abaixo é a referência: se ele informar uma versão anterior à 4.0.0, faça
upgrade para uma versão do Debian/Ubuntu com suporte atual ou instale um pacote do
Podman 4+ com suporte da distribuição antes de usar o Mjolnir.

### Fedora

Instale o Podman e os pacotes que fornecem o mapeamento e a rede do modo sem root:

```console
sudo dnf install -y podman shadow-utils slirp4netns ca-certificates
```

### Atribuir intervalos subordinados de UID e GID

Os contêineres sem root precisam de um intervalo subordinado para o usuário do
Mjolnir em **ambos** os arquivos, `/etc/subuid` e `/etc/subgid`. Primeiro, inspecione
as entradas atuais:

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
```

Se algum dos comandos não produzir saída, um administrador precisa atribuir um
intervalo não usado. Em uma máquina nova onde `100000-165535` ainda não está
alocado, este comando cria um intervalo de 65.536 IDs para o usuário atual:

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
```

Não reutilize esse intervalo de exemplo quando ele pertencer a outra conta; escolha
outro intervalo sem sobreposição, de acordo com a política de contas do host.
Encerre completamente a sessão de login e entre novamente depois de alterar qualquer
um dos arquivos. Depois, execute:

```console
podman system migrate
```

## Verificação

Cada comando aqui é uma pós-condição. Resolva uma falha antes de executar o Mjolnir.
Execute-os manualmente para diagnosticar um host; `mj doctor --json --smoke` verifica
as seções 1 a 4 para cada destino configurado e informa as mesmas falhas com uma
correção exata.

### 1. O Podman está instalado e é compatível

```console
podman --version
```

Esperado: a versão informada é 4.0.0 ou mais recente. Por exemplo,
`podman version 5.4.2` e `podman version 4.0.3` passam; `3.x` falha. Faça upgrade do
Podman como descrito acima.

### 2. O modo sem root e os mapeamentos subordinados funcionam

No Linux e no WSL2:

```console
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman info --format json
```

Esperado:

- `podman info` informa `"rootless": true` em `host.security`.
- As entradas de `host.idMappings.uidmap` mapeiam o ID de contêiner `0` e pelo menos
  um ID adicional (normalmente uma primeira entrada para o ID `0` seguida de uma
  entrada que começa no ID `1` com um intervalo grande). Por exemplo:

  ```json
  [
    { "container_id": 0, "host_id": 1000, "size": 1 },
    { "container_id": 1, "host_id": 100000, "size": 65536 }
  ]
  ```

- No Linux e no WSL2, os dois comandos `grep` imprimem uma entrada para o usuário
  atual.

O próprio Mjolnir executa `podman info` antes de cada sessão Podman local. Ele
verifica as mesmas duas coisas, o que detecta um login ou uma máquina sem intervalo
subordinado utilizável. Se `podman info` informar o modo rootful ou não conseguir se
conectar, consulte “O Podman informa o modo rootful ou não consegue se conectar” em
“Falhas comuns e correções exatas”, abaixo.

### 3. A imagem configurada do ambiente de execução está disponível

Defina `IMAGE` como a imagem usada pelo destino. O exemplo usa a padrão:

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
podman pull "$IMAGE"
podman image exists "$IMAGE"
```

Os dois comandos precisam terminar com código zero. Para uma imagem criada
localmente, use `podman image exists "$IMAGE"` para verificá-la.

### 4. Um contêiner pode ser executado, executar um comando e ser removido

Defina `IMAGE` como a imagem do destino configurado. Os comandos abaixo funcionam
como estão escritos com a imagem de sessão padrão:

```console
IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest
CHECK_NAME="mj-podman-check-$$"
podman run --init --detach --name "$CHECK_NAME" "$IMAGE" sleep infinity
podman exec "$CHECK_NAME" /bin/sh -c 'printf "Mjolnir Podman exec works\n"'
podman rm --force "$CHECK_NAME"
```

Esperado: cada comando termina com código zero, o comando `exec` imprime `Mjolnir Podman exec
works`, e `podman container exists "$CHECK_NAME"` termina com código diferente de
zero depois do comando de remoção.

### 5. Os contêineres conseguem acessar o GitHub por HTTPS

Esta verificação independente usa uma imagem pequena com o curl, portanto não supõe
que o curl esteja presente em toda imagem personalizada de ambiente de execução:

```console
podman run --rm docker.io/curlimages/curl:8.10.1 \
  -fsSIL --max-time 15 https://github.com/ -o /dev/null
```

Esperado: código de saída zero. Isso confirma o DNS, a rede dos contêineres sem root,
os certificados de CA e o acesso HTTPS de saída necessários para clonar os bundles
do GitHub.

## Falhas comuns e correções exatas

### `newuidmap` ou `newgidmap` está ausente

Verifique os auxiliares:

```console
command -v newuidmap
command -v newgidmap
```

Se algum dos comandos falhar, instale o pacote que os fornece, inicie uma nova sessão
de login e execute a verificação novamente:

```console
sudo apt install -y uidmap
# or, on Fedora:
sudo dnf install -y shadow-utils
```

### Nenhuma entrada em `/etc/subuid` ou `/etc/subgid` depois que o usuário foi criado

Crie intervalos sem sobreposição para o usuário do Mjolnir, depois saia e entre
novamente:

```console
sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 "$USER"
grep -E "^$(id -un):" /etc/subuid
grep -E "^$(id -un):" /etc/subgid
podman system migrate
```

Se o intervalo de exemplo já estiver atribuído, o administrador precisa escolher um
intervalo não usado. Não edite os mapeamentos de outra conta.

### O Podman informa o modo rootful ou não consegue se conectar

`podman info` informa `"rootless": false` quando o Podman é executado como root.
O Mjolnir exige um mecanismo sem root.

No Linux e no WSL2, execute o Mjolnir como o usuário comum, sem `sudo`. Se uma
conexão remota estiver selecionada, desfaça a seleção e verifique o mecanismo local:

```console
unset CONTAINER_HOST CONTAINER_CONNECTION
podman info --format json
```

O Mjolnir rejeita um mecanismo `serviceIsRemote` no Linux porque o destino local
registraria contêineres em outro host. Em vez disso, use um destino Podman `ssh` para
outra máquina.

### O pull ou o HTTPS do GitHub falham dentro de um contêiner

Primeiro, distinga o DNS/TLS do host da rede do contêiner com o comando HTTPS acima.
Instale `ca-certificates` e `slirp4netns` com os comandos da distribuição se eles
estiverem ausentes. Os proxies corporativos precisam ser configurados para o ambiente
do Podman sem root e repassados aos contêineres de acordo com a política da
organização; nunca coloque credenciais de proxy na configuração do Mjolnir que recebe
commit.

### WSL2

Use uma distribuição **WSL2** atual, não o WSL1. No Windows, verifique a versão e
atualize o kernel do WSL quando o Podman informar `operation not permitted` ou quando
os namespaces de usuário estiverem indisponíveis:

```powershell
wsl -l -v
wsl --update
wsl --shutdown
```

Depois, reabra a distribuição Linux, instale o Podman e o `uidmap` dentro dela,
configure `/etc/subuid` e `/etc/subgid` lá e execute novamente todos os comandos de
verificação. O Mjolnir usa a CLI do Podman diretamente e não exige um socket da API do
Podman nem um serviço systemd, mas a rede sem root ainda exige o suporte do kernel do
WSL2 e o `slirp4netns` (ou a configuração `pasta` da distribuição). Mantenha os
repositórios do Mjolnir e o armazenamento do Podman no sistema de arquivos Linux (por
exemplo, em `~/`), não em `/mnt/c`, para ter permissões Linux corretas e um desempenho
do sistema de arquivos overlay substancialmente melhor.
