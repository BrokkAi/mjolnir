---
title: Agente ACP
description: Executar o Mjolnir como o agente com quem um programa conversa, para que um cliente ACP receba sessões gerenciadas em destinos locais, em contêiner, SSH e EC2.
sourceHash: "5384b83425bd"
---

O `mj acp` faz o Mjolnir se apresentar como um agente de código para qualquer
programa que fale o [Agent Client Protocol](https://agentclientprotocol.com/).
O programa inicia `mj acp` em vez de um harness como `codex` ou
`claude-agent-acp`, e cada sessão que ele cria é uma sessão do Mjolnir: ela é
executada em um destino configurado, aparece em `mj sessions` e no
visualizador web, é indexada para pesquisa e pode ser direcionada, ter o ponto
de controle salvo e ser retomada como qualquer outra.

Isto é para programas que conduzem um agente por conta própria — um
escalonador, um bot ou um editor que aceita um comando de agente
personalizado. Se você conduz os agentes manualmente, o que você quer é a
[interface do terminal](/pt-br/terminal-surface/).

## Iniciar

Aponte o comando de agente do programa para `mj acp`:

```text
mj acp --workspace <name> [--profile <id>] [--target <id>] [--bundle <id>]
       [--on-exit keep|suspend|destroy]
```

| Flag | Significado |
| --- | --- |
| `--workspace <name>` | O espaço de trabalho em que as sessões são criadas. Obrigatória: toda sessão fica em um espaço de trabalho listado pelo dashboard e pelo visualizador web. Sem ela, o `mj acp` termina imediatamente, listando os espaços de trabalho e como criar um (`mj workspaces create <name>`). Um nome que nenhum espaço de trabalho tem é recusado da mesma forma na inicialização, verificado em relação aos espaços de trabalho do daemon em execução ou, quando nenhum daemon está em execução, aos salvos, de modo que nenhum daemon é iniciado só para recusá-lo. |
| `--profile <id>` | O [perfil](/pt-br/profiles/) cuja conta e cujo harness executam a sessão. Quando omitida, segue o padrão salvo. |
| `--target <id>` | O [destino](/pt-br/targets/) em que a sessão é executada: esta máquina, um contêiner, um host SSH ou uma instância EC2. Quando omitida, segue o padrão salvo. |
| `--bundle <id>` | O [bundle](/pt-br/workspaces-bundles/) a provisionar em um destino gerenciado. Sem ele, o diretório de trabalho que o cliente envia se torna o projeto, que é o que um destino local precisa. |
| `--on-exit <policy>` | O que acontece com as sessões que este processo criou quando ele termina: `keep` (o padrão), `suspend` ou `destroy`. Consulte [Quando o programa termina](#quando-o-programa-termina). |

`--workspace` é obrigatória. As outras flags são opcionais, e uma flag omitida
é resolvida da mesma forma que o `mj new` a resolve:

```sh
mj workspaces create editor
mj acp --workspace editor
mj acp --workspace editor --profile codex-work --target builder --bundle product
```

O comando aparece em `mj --help`. Ele se conecta ao seu daemon e o inicia se
ele não estiver em execução, portanto a primeira sessão pode demorar um pouco
enquanto o daemon sobe. O `mj api-info` informa o daemon que ele alcançou.

Para iniciar o repositório principal de um bundle em um commit completo
registrado, em uma nova branch privada:

```sh
mj acp --workspace town --profile codex-work --target builder --bundle product \
  --at 0123456789abcdef0123456789abcdef01234567 \
  --branch town/run-123
```

`--at` exige `--bundle` e sempre faz o checkout do repositório principal do
bundle; os outros repositórios usam os padrões deles. Omitir `--branch` deixa o
HEAD destacado. `--base <revision>` define uma base de diff diferente; o padrão
é `--at`. Sem `--at`, `--branch` indica uma branch existente para fazer
checkout. Consulte o [contrato de criação de sessão](/pt-br/api-reference/#create-a-session)
para a semântica de falha, de nova tentativa e de recibo. O `session/new`
espera a preparação e informa uma falha antes que um prompt possa ser
executado. O ID de sessão retornado em caso de sucesso é o ID de sessão do
Mjolnir, que pode ser usado com o endpoint HTTP de sessão para ler os valores
`at`, `branch` e `base` guardados. A posse e `--on-exit` também se aplicam a
sessões cuja preparação ainda está em andamento ou falhou; criar uma sessão
pela API HTTP não permite que outro adaptador se conecte a ela.

## O que uma sessão se torna

O `session/new` cria uma sessão comum do Mjolnir e responde com o id dela,
portanto o id que o cliente vê é o id que o `mj sessions` exibe. Nada na sessão
é especial por ter sido iniciada por um programa: ela é durável, tem pontos de
controle, aparece no visualizador e a transcrição dela pode ser pesquisada no
índice de sessões. [Ciclo de vida das sessões](/pt-br/sessions/) explica como
explorar, suspender, retomar e exportar uma sessão.

A resposta espera até que o provisionamento termine e o worker esteja pronto
para o primeiro prompt. Uma inicialização lenta de contêiner ou de SSH pode,
portanto, manter o `session/new` pendente por vários minutos. Uma inicialização
que falha retorna um erro com o id da sessão e a causa; uma inicialização ainda
pendente depois de dez minutos retorna um erro indicando a sessão a
inspecionar. As outras solicitações ACP e as desconexões do consumidor
continuam respondendo durante essa espera.

O id do cliente também é a única chave de que ele precisa. Um prompt só pode
indicar uma sessão criada pelo mesmo processo `mj acp`, portanto um cliente não
consegue conduzir sessões que por acaso estão no mesmo daemon.

## Métodos compatíveis

| Método ACP | O que este agente faz |
| --- | --- |
| `initialize` | Responde com o ACP v1 e não declara nenhuma capacidade opcional. |
| `session/new` | Cria uma sessão do Mjolnir e retorna o id dela. |
| `session/prompt` | Executa um turno, emite a resposta do turno e responde com um motivo de parada. |
| `session/cancel` | Interrompe o turno; o prompt responde `cancelled`. |
| `session/update` | A única notificação que este agente envia, levando a mensagem final do turno como um `agent_message_chunk`. |

Estes ficam deliberadamente de fora:

- **Nenhum método de autenticação.** O login pertence ao perfil no
  controlador; execute `mj login --profile <id>` lá.
- **Nenhuma solicitação `fs/*` ou `terminal/*` ao cliente.** O espaço de
  trabalho, o shell e os arquivos pertencem ao próprio worker da sessão no
  destino dela, portanto nunca se pede ao cliente que os forneça — e é isso que
  faz funcionar a execução em um lugar que não é a máquina do cliente.
- **Nenhum modo de sessão nem opção de configuração.** O modelo e o esforço de
  raciocínio ainda não podem ser selecionados por esta interface; defina-os na
  sessão depois, a partir de uma interface que possa alterá-los.
- **Nenhum streaming.** A resposta chega como uma única mensagem quando o turno
  termina, e não token por token.

Um prompt contribui com o texto dele. Anexos e links de recursos são ignorados
em vez de recusados, porque um link de recurso indica algo no espaço de
trabalho em que a sessão já é executada, e o agente dela pode lê-lo
diretamente. Um prompt que não traz nenhum texto é recusado, já que não haveria
nada para executar.

## Como um turno termina

| O turno | O motivo de parada que o cliente vê |
| --- | --- |
| terminou | `end_turn` |
| foi cancelado pelo cliente ou interrompido | `cancelled` |
| falhou, atingiu um limite de cota, esgotou o tempo ou teve a sessão parada | `refusal` |

Somente um turno que terminou informa `end_turn`. Um programa que trata
`end_turn` como sucesso depende disso, portanto um turno que falhou ou foi
limitado pela cota nunca é apresentado como um turno terminado.

Um turno que para para fazer uma pergunta ao cliente é tratado de outra forma,
porque este adaptador não tem nenhuma pessoa a quem perguntar. O Mjolnir
interrompe o turno e responde ao prompt com um erro indicando a pergunta,
portanto o programa falha de forma visível, com um motivo, em vez de esperar
uma resposta que nunca virá.

## Quando o programa termina

O adaptador termina quando o programa fecha o lado dele do pipe. Qualquer turno
ainda em execução é interrompido primeiro, porque nada mais pode acompanhá-lo
nem direcioná-lo. O que acontece com as sessões em seguida é escolha da
política de saída, e a política cobre todas as sessões que este processo
`mj acp` criou, qualquer que tenha sido o fim dos turnos delas: terminados,
recusados, com falha, cancelados ou cortados quando o pipe foi fechado.

| `--on-exit` | Cada sessão fica | Use para |
| --- | --- | --- |
| `keep` (padrão) | exatamente como estava, ativa no destino dela | um programa cujas sessões uma pessoa acompanha depois |
| `suspend` | com o ponto de controle salvo, com o worker e o destino liberados; `mj resume --session <id>` a traz de volta | um escalonador que quer as execuções guardadas, mas não em execução |
| `destroy` | com o ambiente e o arquivo de recuperação removidos; a conversa indexada no índice de histórico; a branch de origem legada mantida | um escalonador de execução única que obtém a resposta do turno |

Um escalonador de execução única — um que inicia o `mj acp` para um único
prompt, lê a resposta e termina — deve usar `destroy`, ou `suspend` se uma
pessoa puder querer examinar uma execução depois. Com `keep`, um escalonador
assim deixa para trás uma sessão, um worker e um espaço de trabalho ativos a
cada execução, e não tem mais nenhum id para limpá-los depois que o adaptador
termina.

`suspend` e `destroy` esperam o daemon terminar, portanto o adaptador pode
levar alguns minutos para terminar depois que o pipe é fechado: uma suspensão
salva primeiro o ponto de controle do espaço de trabalho. Um programa deve
fechar a entrada padrão e depois esperar o processo terminar, em vez de
matá-lo. `SIGTERM`, `SIGINT` e `SIGHUP` também executam a política; `SIGKILL`
não consegue executá-la e deixa as sessões como `keep` deixaria. Com `keep`, um
sinal encerra o adaptador no ponto em que ele está, como sempre aconteceu.

`destroy` espera que um turno interrompido pare antes de remover uma sessão. Um
turno que não para em até um minuto não é destruído, portanto nenhum trabalho é
removido enquanto ainda está sendo gravado.

O adaptador termina com o status 0 quando todas as sessões foram desativadas
como pedido. Quando alguma não foi — o daemon recusou, a operação falhou ou não
terminou a tempo —, o adaptador termina com um status diferente de zero e um
erro na saída de erro padrão que indica cada uma dessas sessões, o que deu
errado e o estado em que ela ficou. Uma suspensão é recusada para um clone cujo
trabalho Git não foi verificado como enviado por push, já que liberá-lo poderia
perder esse trabalho; `mj suspend --session <id> --acknowledge-unpublished-work`
o libera depois que você tiver verificado. Uma suspensão que falhou deixa a
sessão ativa, e uma sessão que não foi destruída continua lá; em qualquer caso,
`mj sessions --session <id>` a mostra, e `mj suspend` ou `mj destroy` tenta
novamente. Uma criação ainda em andamento quando o programa sai é aguardada,
para que a sessão dela também seja desativada; uma criação que o daemon recusou
não criou nenhuma sessão, portanto não há nada a desativar. Um adaptador que
não criou nenhuma sessão porque o `session/new` foi recusado, por exemplo por
causa de um espaço de trabalho desconhecido, termina com um status diferente de
zero e essa recusa na saída de erro padrão. Uma solicitação recusada chega ao
programa como um erro JSON-RPC cujo `message` é a própria recusa.

As sessões mantidas ou suspensas são duráveis: um turno interrompido pelo
fechamento do pipe deixa uma sessão que o `mj` pode retomar, e o trabalho cujo
ponto de controle tinha sido salvo continua lá. Consulte [Durabilidade e
recuperação](/pt-br/durability/).
