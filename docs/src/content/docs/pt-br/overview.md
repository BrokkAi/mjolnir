---
title: O que é o Mjolnir?
description: Entender o propósito, os limites, os harness de código compatíveis e os destinos de execução do Mjolnir.
sourceHash: "b8f349cbf67d"
---

O Mjolnir (`mj`) é um gerenciador de sessões para agentes de código que
provisiona os ambientes de execução deles e permite continuar o trabalho entre
harness, contas e máquinas. Ele é compatível com Codex, Claude Code, Kimi Code,
Grok Build, Muse Code, OpenCode, DSH e Antigravity por meio do Agent Client
Protocol (ACP), com um dashboard no terminal e uma interface web pessoal.

Escolha uma conta de harness independentemente do destino onde ela é
executada. O Mjolnir provisiona contêineres ou instâncias, sincroniza
credenciais e pode mover a sessão para outro destino ou harness compatível. A
retomada no mesmo harness restaura o estado nativo da sessão; a retomada em
outro harness preserva a conversa visível e o estado do repositório e fornece
ao novo harness um resumo de transição condensado.

O Mjolnir foi projetado para o ponto em que “um agente em um terminal” deixa de
escalar: várias contas, vários repositórios, várias máquinas e trabalho que
deve continuar depois que a janela do terminal é fechada.

O Mjolnir 2.x é uma nova geração do produto. Ele é um plano de controle de
sessões, não uma continuação do cliente interativo 1.x. Conceitos e
configurações de uma instalação 1.x não devem ser copiados para uma
configuração da versão 2.

## Como as partes se encaixam

Uma instalação do Mjolnir tem quatro partes principais:

1. O **daemon controlador** mantém o banco de dados local de sessões,
   provisiona destinos, sincroniza credenciais e serve a interface web.
2. Um **destino** é o lugar onde uma sessão é executada: uma cópia de trabalho
   ou um clone local, um contêiner ou uma máquina SSH nomeada, incluindo um host
   EC2 persistente.
3. Um **worker de sessão** é executado nesse destino ao lado do harness
   selecionado. Ele mantém a fila durável de comandos e o diário de eventos,
   portanto não depende de um cliente de terminal conectado.
4. O **dashboard no terminal** e a **interface web** são clientes
   do daemon. Desconectar um cliente não para a sessão.

Um perfil seleciona uma conta de harness, e um destino seleciona o limite de
execução. As sessões em contêineres gerenciados usam um bundle (um conjunto
nomeado de repositórios) que descreve os
repositórios do espaço de trabalho delas; as sessões bare, em vez disso,
selecionam um diretório de projeto existente, que pode ser uma simples pasta
local. Consulte [Perfis e harness](/pt-br/profiles/), [Espaços de trabalho e
bundles](/pt-br/workspaces-bundles/) e [Destinos](/pt-br/targets/).

## Objetivos

O Mjolnir foi criado para:

- executar muitas sessões simultâneas e manter duráveis os prompts, a saída e o
  trabalho em fila delas;
- combinar os modos irrestritos dos agentes com destinos descartáveis e
  isolados;
- salvar o ponto de controle de uma sessão em um arquivo de recuperação
  verificado e retomá-la em um destino recém-provisionado;
- manter um único perfil de harness canônico no controlador enquanto sincroniza
  com as sessões ativas um subconjunto definido por uma lista de permissões;
- mostrar sessões, capacidade dos destinos, cota das contas e estado das
  credenciais em um único plano de controle;
- falhar de forma visível quando não for possível comprovar a segurança de um
  ponto de controle, de uma operação de destino ou de um limite de versão; e
- continuar utilizável por pessoas, pelas interfaces de terminal e web, e por
  agentes de código, por meio de diagnósticos legíveis por máquina e de uma CLI
  programável por scripts.

## Fora do escopo

O Mjolnir deliberadamente não tenta ser nenhum dos itens a seguir:

- **Um agente de código.** Ele não planeja o trabalho, não edita código nem
  seleciona um modelo por você. O harness configurado faz isso.
- **Um instalador privilegiado de host.** Ele não instala o Podman nem o
  Docker, não edita mapeamentos de IDs subordinados, não cria redes na AWS nem
  torna um host SSH acessível. O `mj doctor` verifica os pré-requisitos e
  informa as correções.
- **Uma ferramenta de clonagem de máquinas.** Ele não copia um diretório home
  inteiro para um destino. Arquivos de inicialização do shell, chaves SSH e
  GPG, estado do editor, configuração de nuvem e credenciais arbitrárias de
  pacotes ficam fora do contrato de preparação dos perfis.
- **Um serviço multiusuário para equipes.** Um daemon por usuário é dono do
  armazenamento de sessões. A interface web é um controle remoto pessoal com um
  único domínio de confiança de visualizador, não um sistema de autorização
  para uma equipe.
- **Um escalonador.** O Mjolnir informa a capacidade dos destinos, mas não faz
  balanceamento de carga nem rejeita trabalho com base na utilização.
- **Um gerenciador que modifica destinos no lugar.** Contêineres e instâncias
  descartáveis são reconstruídos a partir de arquivos de recuperação. Pacotes e
  arquivos fora do espaço de trabalho declarado não fazem parte do estado
  durável do destino.
- **Um conversor de formatos de melhor esforço.** Formatos de relay e de
  recuperação não compatíveis são rejeitados em vez de restaurados
  parcialmente.

## Harness compatíveis

Estas são as integrações incluídas no Mjolnir 2.x hoje:

| Harness | Valor de configuração | Credenciais | Visualização de cota | Estado nativo nos pontos de controle | Aprovações do guardião em destinos sem isolamento |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | Sim | Sim | Sim | Sim |
| Claude Code | `claude` | Sim | Sim | Sim | Sim |
| Kimi Code | `kimi` | Sim | Sim | Sim | Sim (guardião do Mjolnir) |
| Grok Build | `grok` | Sim | Sim | Sim | Sim |
| Muse Code | `muse` | Sim | Sim | Sim | Sim |
| Muse Code (ACP nativo) | `muse-native` | Sim | Sim | Sim | Sim (juiz de aprovações do Muse) |
| OpenCode | `open-code` | Sim | Não | Sim | Sim (guardião do Mjolnir) |
| DSH | `dsh` | Chave de API | Não (cobrança por uso, mostra `API`) | Sim | Sim (guardião do Mjolnir) |
| Antigravity | `antigravity` | Login do Google | Sim | Sim | Sim (guardião do Antigravity) |

“Estado nativo” significa que o Mjolnir consegue retomar a própria sessão do
harness quando o mesmo harness é selecionado novamente. Uma retomada em outro
harness, por sua vez, restaura o espaço de trabalho e fornece um resumo de
transição de tamanho limitado, derivado da transcrição canônica. Consulte
[Durabilidade e recuperação](/pt-br/durability/).

O Antigravity usa o próprio guardião e revisor em destinos sem isolamento.
Kimi Code, OpenCode e DSH não têm revisor próprio e executam comandos no
host sem sandbox. Em um destino sem isolamento que mantém as aprovações
configuradas, o [guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir)
revisa cada ação sobre a qual eles perguntam, usando o mesmo harness e o mesmo
modelo. Atualmente, o adaptador `muse` aceita uma única raiz de espaço de
trabalho; portanto, use um bundle de um único repositório ou um único diretório
de projeto bare, sem diretórios anexados; `muse-native` aceita
raízes adicionais.

## Máquinas e ambientes de execução compatíveis

Uma máquina é um host: `local` (este computador) ou `ssh` (um host nomeado,
incluindo hosts EC2 criados com `mj ec2 create`). Um ambiente de execução diz
como a sessão é executada nela.

| O que você obtém | Ambiente de execução | Máquina | Política de execução | Limite da sessão |
| --- | --- | --- | --- | --- |
| Cópia de trabalho local ou clone isolado | `bare` | `local`, em um host controlador Linux ou macOS | Aprovações configuradas | Diretório existente ou clone independente em `.mj/clones/` |
| Contêiner Podman | `podman` | `local`, no Linux ou no WSL2 | Sem restrições | Contêiner descartável |
| Contêiner Docker | `docker` | `local`, com um daemon Docker Linux acessível, inclusive em uma VM no macOS | Sem restrições | Contêiner descartável |
| Apple container | `apple-container` | `local` ou uma máquina `ssh`, no macOS 26+ com Apple silicon | Sem restrições | Contêiner descartável |
| Cópia de trabalho remota ou clone isolado | `bare` | uma máquina `ssh`, um host Linux nomeado | Guardião ou sem restrições | Diretório existente ou clone independente nesse host |
| Podman via SSH | `podman` | uma máquina `ssh` | Sem restrições | Contêiner remoto descartável |
| Docker via SSH | `docker` | uma máquina `ssh` | Sem restrições | Contêiner remoto descartável |

“Aprovações configuradas” significa que o perfil do harness continua no
controle do próprio comportamento de aprovação. “Sem restrições” significa que
o Mjolnir seleciona deliberadamente o modo de acesso total do harness e conta
com o limite do ambiente de execução para conter o raio de impacto. Os
controles exatos e os limites de dados estão documentados em
[Limites de segurança](/pt-br/security/).

Use um destino bare local quando quiser especificamente que o agente opere na
sua máquina sob as aprovações normais dele. Use um contêiner para ter um
ambiente descartável com acesso total. Use SSH ou EC2 quando o trabalho
precisar de outro host, de outra arquitetura ou de outro pool de capacidade. Os
requisitos de cada ambiente de execução estão reunidos no
[guia de destinos](/pt-br/targets/).

O controlador, o visualizador e o worker bare local são executados no Linux e
no macOS. No macOS, o Apple container, o Docker por meio de uma
VM Linux e os destinos remotos também estão disponíveis. O Windows nativo não é
compatível; em vez disso, execute o Mjolnir no WSL2.

## Próximos passos

- [Instale o Mjolnir](/pt-br/install/) e siga o [Início rápido](/pt-br/quickstart/)
  para uma primeira sessão.
- Leia [Interface do terminal](/pt-br/terminal-surface/) para conhecer o
  dashboard e as teclas globais dele.
- Revise [Limites de segurança](/pt-br/security/) antes de selecionar um destino
  sem restrições ou remoto.
- Leia [Durabilidade e recuperação](/pt-br/durability/) antes de confiar em uma
  sessão para trabalho sem supervisão.
- Explore [Notificações](/pt-br/notifications/), o [Dashboard de uso e a cota](/pt-br/usage-and-quota/), a [delegação](/pt-br/sessions/#como-funcionam-os-subagentes-do-mjolnir) e o [GitHub Watch](/pt-br/github-watch/).
