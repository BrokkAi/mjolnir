---
title: Destinos do Apple container
description: Instalar e verificar o ambiente de execução de contêineres da Apple para sessões descartáveis do Mjolnir em Apple silicon.
sourceHash: "8dc266986b9e"
---

Um ambiente de execução `apple-container` executa cada sessão em um contêiner
Linux separado por meio da CLI `container` da Apple. Ele está disponível apenas
em Apple silicon com o macOS 26 ou mais recente e, como todo destino isolado,
executa o harness selecionado no modo irrestrito dele.

## Instalar o ambiente de execução

Instale o pacote oficial assinado da Apple seguindo as
[instruções de instalação do projeto container](https://github.com/apple/container#initial-install).
O Mjolnir não o baixa nem o instala por você.

O Mjolnir inicia o serviço quando uma sessão precisa dele. Se encontrar o
serviço parado, ele executa `container system start --enable-kernel-install`,
que instala o kernel padrão se necessário. O daemon do Mjolnir também inicia o
serviço local em segundo plano na inicialização quando um destino local do Apple
container está configurado.

Em um Mac Intel ou em uma versão mais antiga do macOS, use um
[destino SSH remoto](/pt-br/ssh/) ou um [destino EC2](/pt-br/aws/) em vez disso.

## Configurar um destino

O Mjolnir fornece esse destino local automaticamente no macOS e verifica o
ambiente de execução antes de permitir que ele seja selecionado. Personalize-o
em **prefix+s Configurações → Ambientes de execução**:

```toml
[targets.apple-container]
kind = "apple-container"
```

O destino aceita os campos comuns de contêiner:

| Chave | Obrigatória | Significado |
| --- | --- | --- |
| `image` | não | Imagem Linux usada para cada nova sessão; o padrão é `ghcr.io/brokkai/mjolnir/session-base:latest`, a imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os harness de agente pré-instalados em versões fixadas. |
| `pull_policy` | não | `auto` (padrão), `always`, `newer`, `missing` ou `never`. |
| `platform` | não | Plataforma explícita da imagem, quando a seleção do ambiente de execução precisa dela. |
| `cpus` | não | Valor alternativo de CPU do backend quando uma inicialização pela API omite uma alocação por sessão. |
| `memory` | não | Valor alternativo de memória do backend quando uma inicialização pela API omite uma alocação por sessão. |
| `environment` | não | Variáveis de ambiente adicionadas dentro do contêiner. |

O Apple container não aceita a substituição `workspace_storage` do Podman. Cada
sessão recebe um espaço de trabalho isolado gerenciado pelo ambiente de
execução.

O assistente de nova sessão da TUI não usa `cpus` e `memory` como seleção
inicial. Ele começa com a alocação memorizada para o Mac ou, quando nenhuma foi
memorizada, com a base de 4 CPUs/8 GiB. Selecionar **Salvar como dimensionamento
padrão** armazena o padrão escolhido por host. A alocação por sessão selecionada
tem precedência sobre esses valores alternativos do backend definidos no destino.

O Mjolnir calcula o orçamento dos Apple containers com base na CPU e na RAM
físicas do Mac, e não em cada VM de forma independente. Ele reserva um quinto da
RAM física para o macOS e soma os limites configurados de todos os contêineres
de que é dono. A interface informa a RAM restante efetiva: a compressão de
memória e as páginas recuperáveis não contam como capacidade adicional. Uma
inicialização que ultrapassaria esse orçamento de RAM é recusada, incluindo uma
retomada ou uma movimentação para um destino do Apple container. As VMs da Apple
não devolvem ao macOS a memória liberada. Uma sobrealocação de CPU gera um
aviso, e a inicialização prossegue. O Docker e o Podman no mesmo Mac também
permitem a sobrealocação de RAM, com um aviso. O Mjolnir nunca para uma sessão
automaticamente para liberar espaço.

O Apple container participa do download de imagens em segundo plano do daemon,
como o Podman e o Docker: uma imagem configurada que o host não tem é baixada
alguns segundos depois que o daemon inicia, e uma tag móvel elegível é
atualizada a cada hora, com `container image inspect` e `container image pull`.
Ele também avalia a `pull_policy` ao provisionar cada sessão, de modo que uma
atualização de imagem elegível ainda acontece como parte da inicialização.

## Executar em outro Mac

O ambiente de execução pode ficar em uma máquina SSH, o que permite que um
controlador Linux — ou um Mac Intel — use o Mac com Apple silicon ao lado dele:

```toml
[machines.mac]
kind = "ssh"
host = "mac.example.com"
user = "dev"

[targets.mac-apple]
kind = "apple-container"
machine = "mac"
```

Instale o ambiente de execução no Mac remoto seguindo as [instruções de
instalação](https://github.com/apple/container#initial-install). O Mjolnir
inicia o serviço no Mac remoto quando uma sessão precisa dele e executa o
`container` com o `PATH` do sistema do Mac, que inclui `/usr/local/bin`.
Verifique a configuração antes de adicionar a máquina:

```console
ssh mac.example.com /usr/local/bin/container --version
ssh mac.example.com /usr/local/bin/container system status --format json
```

Quando você salva essa máquina, o Mjolnir a sonda via SSH — `uname -sm`,
`sw_vers -productVersion`, `container --version` e
`container system status --format json`. Serviços em execução e parados são
igualmente elegíveis em **Configurações → Ambientes de execução**.
O `mj doctor` a verifica da mesma forma. Todos os comandos da sessão são
executados nesse Mac; o controlador precisa do `ssh`, mas não de um ambiente de
execução de contêiner local. O Mac e o serviço de contêiner dele continuam em
execução quando as sessões param.

## Verificar de ponta a ponta

Execute as verificações estáticas e depois opte pelo teste de fumaça
descartável:

```console
mj doctor --json
mj doctor --json --smoke
```

O teste de fumaça usa a imagem configurada do destino, cria um contêiner
descartável, executa `true` e o remove. Se não existir nenhum ambiente de
execução `apple-container`, o doctor usa uma pequena imagem padrão. O teste de
fumaça inicia um serviço parado.

Na inicialização, o Mjolnir verifica o serviço, prepara a imagem, cria o
contêiner rotulado, instala ou descobre o Git e a ponte ACP selecionada e clona
o [bundle](/pt-br/workspaces-bundles/) configurado em `/workspace`. As mesmas
regras de [ponto de controle verificado e retomada em um destino
novo](/pt-br/durability/) dos outros destinos isolados se aplicam.

Consulte [Destinos de contêiner](/pt-br/containers/) para a atualização de
imagens, o cache de clones, os diretórios anexados, as credenciais e o comportamento de
recuperação comuns a todos os ambientes de execução de contêiner. Consulte
[Imagens personalizadas](/pt-br/custom-images/) antes de substituir a imagem de
agente de referência.
