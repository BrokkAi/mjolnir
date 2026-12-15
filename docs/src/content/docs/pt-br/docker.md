---
title: "Docker para o Mjolnir"
description: "Configuração do Docker, diretórios anexados com OverlayFS, ciclo de vida e verificação para os destinos de contêiner do Mjolnir."
sourceHash: "09324e29ece5"
---

Este é o contrato operacional para os hosts que executam destinos Docker do Mjolnir.
O Mjolnir controla a CLI do Docker e exige que ela alcance um daemon Docker Linux.
Para o Docker nesta máquina, os diretórios de origem anexados precisam estar visíveis
dentro do sistema de arquivos do daemon Docker. No Linux com um daemon nativo, os
diretórios anexados com cópia na gravação usam OverlayFS, e o armazenamento gravável fica em volumes
gerenciados pelo Docker. No macOS, todo daemon Docker (Docker Desktop, Colima,
OrbStack) é executado em uma VM Linux que acessa os diretórios do host por meio de um
compartilhamento de arquivos, como o Docker Desktop também faz no Linux. Um
compartilhamento de arquivos não pode servir de base para um overlay, portanto,
nesses daemons, os diretórios anexados com cópia na gravação são montados como somente leitura, e o
Mjolnir informa cada um deles quando a sessão inicia. O diretório ainda precisa estar compartilhado com a VM. Para o Docker em uma máquina SSH, as origens anexadas
ficam no host SSH configurado. O controlador usa a CLI do Docker e não instala o
Docker localmente para um destino SSH.

## Configurar um destino

```toml
[targets.docker]
kind = "docker"
```

Um destino Docker via SSH usa a configuração existente do OpenSSH e executa as
operações de sistema de arquivos do Docker no host remoto:

```toml
[machines.builder]
kind = "ssh"
host = "builder"

[targets.builder-docker]
kind = "docker"
machine = "builder"
```

O valor `host` é um endereço SSH (geralmente um alias de
`~/.ssh/config`). Ele precisa aceitar `ssh builder true` de forma não interativa;
configure as chaves e a verificação de host antes de executar `mj doctor`. O usuário
remoto precisa conseguir executar o Docker, e o Docker Engine precisa estar instalado
e em execução lá. O Mjolnir não encaminha um socket do Docker, não cria um contexto do
Docker nem instala o Docker na máquina controladora.

Antes da inicialização, o Mjolnir executa:

```console
docker info --format '{{json .}}'
```

O comando precisa ser bem-sucedido e informar `linux` como o sistema operacional do
servidor. Quando o Docker sem root informa que não consegue impor um limite de CPU ou
de memória solicitado, o Mjolnir descarta esse limite e mostra como configurar a
delegação de cgroups. Para cada sessão, o Mjolnir inicia um contêiner desanexado e
rotulado, usa `docker exec` e `docker cp` para o worker e os arquivos dele, e remove
exatamente esse contêiner somente depois que o ponto de controle é salvo com sucesso.

Cada sessão também monta um volume Docker privado, armazenado em disco, em `/tmp`,
com o modo 1777 para que usuários de imagem que não são root possam criar arquivos
temporários. As gravações temporárias vão diretamente para o sistema de arquivos do
host do daemon em vez da camada overlay gravável do contêiner. Esse volume fica fora
dos pontos de controle e é removido depois do contêiner, portanto o conteúdo dele é
perdido quando o ambiente da sessão é destruído. Um diretório anexado explicitamente
em `/tmp` mantém o comportamento configurado.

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
compatíveis. Não há alternativa destrutiva.

Visualize e coloque na fila pela CLI:

```console
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

O padrão `pull_policy = "auto"` inicia com `docker run --pull=missing`, portanto uma
sessão começa a partir da imagem em cache. Em vez disso, o daemon mantém atualizadas
as imagens remotas `:latest`: uma vez por hora, ele executa `docker pull` e depois
`docker image prune -f` para cada uma dessas imagens. As tags com versão, os nomes
locais e as referências fixadas por digest continuam em cache. O Docker não tem a
grafia `--pull=newer`, portanto o Mjolnir mapeia `newer` e `always` explícitos para
`docker run --pull=always`: o Docker verifica o digest do manifesto no registro e
reutiliza as camadas inalteradas. `missing` e `never` correspondem diretamente às
políticas de execução equivalentes do Docker.

## Windows nativo

No Windows nativo, o Docker Desktop executa o mecanismo Linux dele em uma máquina
virtual. O destino `docker` integrado funciona com ele, sem máquina SSH nem
distribuição Linux própria.

1. Instale o [Docker Desktop](https://www.docker.com/products/docker-desktop/) e
   inicie-o no modo de contêineres Linux.
2. Execute `mj doctor` e depois `mj doctor --smoke`. O segundo comando executa um
   contêiner de teste e anexa a ele um diretório de teste somente leitura.

O Docker Desktop acessa as pastas do Windows por meio de um compartilhamento de
arquivos, que não pode servir de base para um overlay com cópia na gravação,
portanto cada diretório anexado é montado como somente leitura (veja abaixo). O
Mjolnir executa o Docker a partir do Windows PowerShell e não precisa de `sh`.

## Diretórios anexados graváveis

O Mjolnir preserva o mesmo comportamento de diretórios anexados no Docker e no
Podman. Um anexo de diretório gravável lê o diretório do host selecionado, mas grava nos
diretórios upper e work do OverlayFS que pertencem à sessão, deixando inalterado o
diretório original do host. Os diretórios anexados somente leitura continuam sendo
montagens bind somente leitura comuns.

Para cada anexo de diretório gravável, o Mjolnir cria um volume local do Docker rotulado, nesta
forma:

```console
docker volume create --driver local \
  --label dev.mj.managed=true \
  --label dev.mj.session=<session-id> \
  --opt type=overlay \
  --opt device=overlay \
  --opt o=lowerdir=<source>,upperdir=<upper>,workdir=<work> \
  <volume-name>
```

O driver de volume local integrado do Docker repassa essas opções para a operação de
montagem do Linux. Os diretórios upper e work ficam em um volume de suporte separado
e rotulado do Docker, no sistema de arquivos Linux do daemon. Um auxiliar de curta
duração que usa a imagem configurada cria esses diretórios; ele não exige modo
privilegiado. A origem continua sendo o diretório compartilhado do host: o Mjolnir
não a copia para o volume. O Mjolnir verifica os rótulos de propriedade antes de
reutilizar ou remover recursos e recusa volumes ou contêineres auxiliares de
terceiros que entrem em conflito. A camada gravável preserva o proprietário e as
permissões do diretório de origem. Assim como nas montagens comuns do Docker, os
arquivos dos diretórios anexados precisam permitir o acesso pelo usuário configurado da imagem; o
Mjolnir não reescreve o proprietário dos arquivos nem executa a sessão como root.

Em uma inicialização com falha, o Mjolnir remove apenas os recursos que trazem a
identidade de sessão esperada. Na suspensão ou na destruição, ele remove primeiro o
contêiner, depois os volumes rotulados dele e, por fim, o volume de suporte. Ele
mantém o volume de suporte se o contêiner ou um volume não puder ser removido,
evitando a exclusão sob uma montagem ativa.

O OverlayFS exige um daemon Linux com montagens overlay funcionando. Os diretórios
upper e work dele precisam estar no mesmo sistema de arquivos compatível. O Mjolnir
muda automaticamente para somente leitura as origens de diretórios anexados
sabidamente incompatíveis, como NFS, SMB, FUSE, FAT ou outro OverlayFS, e informa essa mudança
durante a inicialização.

## Verificar o Docker e a imagem

Os destinos de sessão usam por padrão `ghcr.io/brokkai/mjolnir/session-base:latest`,
a imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os
harness de agente pré-instalados em versões fixadas. Use
`mj image build` para criar uma imagem por bundle a partir da receita mise do projeto.
O modo de daemon em contêiner usa `ghcr.io/brokkai/mjolnir/daemon`.

Para um destino local, certifique-se de que a CLI consegue alcançar o daemon e baixar
a imagem do destino. Os exemplos usam a imagem de sessão padrão:

```console
docker info
docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Para um destino SSH, execute as verificações equivalentes no host configurado:

```console
ssh builder docker info
ssh builder docker pull ghcr.io/brokkai/mjolnir/session-base:latest
```

Depois, execute as verificações do Mjolnir:

```console
mj doctor --json
mj doctor --json --smoke
```

A verificação normal confere o daemon e cada imagem configurada. O teste de fumaça
cria o diretório de origem temporário dele no diretório home compartilhado do usuário
no macOS, ou no diretório temporário do host no Linux. Com um daemon Linux nativo, ele
anexa o diretório pelo caminho gerenciado do OverlayFS, grava pela visão do
contêiner, confirma que o diretório de origem não mudou e remove o contêiner, o
volume overlay e o volume de suporte. Com um daemon hospedado em uma VM, ele anexa o
diretório como somente leitura, como fazem as sessões ali, e confirma que o
contêiner consegue lê-lo, mas não gravar nele. Um teste de fumaça com falha é
`fixable`, portanto `mj doctor --smoke` termina com código diferente de zero. Os
diretórios de origem fora dos locais compartilhados da VM precisam ser compartilhados
na configuração do Docker Desktop ou do Colima antes de poderem ser anexados. Resolva todos os resultados `fixable` antes de iniciar uma sessão.

## Cache de clones Git e recuperação

Os destinos Docker usam o mesmo cache de clones Git do host que os destinos Podman
locais. Para o Docker em uma máquina SSH, esse cache fica no host SSH. O Mjolnir monta um snapshot da sessão
como somente leitura, permite que o clone dentro do contêiner use emprestados os
objetos dele e recorre a um clone normal pela rede se a preparação do cache falhar.
Os snapshots da sessão são removidos depois do contêiner ao qual pertencem.

Se o Mjolnir encerrar enquanto um contêiner sobrevive, `mj recover scan` encontra os
contêineres Docker que trazem os rótulos de propriedade do Mjolnir, inclusive em um
host Docker via SSH. Por padrão, a varredura inclui apenas os contêineres marcados
com a identidade `dev.mj.instance` da instância atual do Mjolnir. Use
`--all-instances` para incluir outras instâncias e contêineres mais antigos, sem
marcação. A adoção verifica a propriedade e o acesso à instância, inicia um contêiner
parado quando é seguro e reconecta o worker dele. Um ponto de controle/retomada
normal, por outro lado, provisiona um novo contêiner Docker a partir do arquivo de
recuperação verificado no mesmo host. Se o espaço de trabalho original do worker não
estiver no banco de dados do controlador, a adoção agrupa a sessão em um espaço de
trabalho `Recovered`. Um controlador novo só consegue reconstruir a transcrição
enquanto o worker mantém o histórico completo de eventos dele. Depois que um ponto de
controle verificado permite descartar os eventos mais antigos, a recuperação também
exige esse arquivo de ponto de controle; mantenha os dados originais do controlador
ou importe o ponto de controle dele em vez de adotar em um banco de dados vazio.
