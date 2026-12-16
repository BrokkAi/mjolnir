---
title: Limites de segurança
description: Entender as políticas de execução, as credenciais e os dados copiados, os clones Git pela rede, os diretórios e as imagens anexados e a autenticação do visualizador web.
sourceHash: "7cb338a1c5c0"
---

O Mjolnir dá aos agentes de código a capacidade de executar comandos. Por isso,
o modelo de segurança dele é um conjunto de limites explícitos, e não uma
promessa de que os comandos gerados pelos agentes são inofensivos.

**Os ambientes de execução bare preservam as aprovações onde o harness é
compatível com elas; os ambientes de execução isolados são executados sem
restrições.** Um limite descartável restringe os danos ao ambiente de execução,
mas não impede que o agente ou o provedor do modelo dele leiam os dados e as
credenciais colocados intencionalmente dentro desse limite.

## O que sai desta máquina por padrão

O tráfego do próprio agente vai para o provedor do modelo dele, na sua conta,
como aconteceria sem o Mjolnir. Fora isso, uma instalação padrão envia o
seguinte.

| Recurso | O que é enviado | Para onde vai | Como desativar |
| --- | --- | --- | --- |
| Classificador Jev (GLiDE da Fastino) | O veredito de turno concluído envia a conversa recente entre usuário e assistente e fatos da atividade em andamento; a verificação do relatório de devolução envia as evidências do relatório de devolução; a verificação de pergunta repetida em modo ausente envia a pergunta atual e as perguntas recusadas anteriormente; o localizador de perguntas envia a mensagem mais recente do usuário e as respostas candidatas do assistente. | O proxy hospedado `https://mj-jev-proxy.eng-admin-a63.workers.dev`, um proxy operado pela Brokk que encaminha as solicitações ao classificador GLiDE da Fastino. | `[jev] enabled = false` ou **Configurações → Privacidade → Jev (serviço hospedado)**. |
| Verificação de atualizações | O canal da versão instalada é consultado sobre a versão mais recente. Nenhum conteúdo de sessão é enviado. | GitHub Releases, o registro do npm ou o tap do Homebrew no GitHub. | Defina `MJOLNIR_NO_UPDATE_CHECK`. |

Uma única opção interrompe todas as solicitações ao Jev: defina
`enabled = false` em `[jev]` no `config.toml` ou desmarque **Configurações →
Privacidade → Jev (serviço hospedado)**. A partir daí, nada do que aparece nas
linhas do classificador sai da máquina, nem pelo dashboard nem pelas sessões
iniciadas depois. Os workers leem a opção quando iniciam, de modo que uma sessão
que já estava em execução continua enviando o texto dos turnos até que você a
retome ou a reinicie. Do que você abre mão: um turno só termina quando o harness
o encerra, então um turno que fica inativo enquanto o agente espera por você
continua **Trabalhando** até que o harness informe o fim do turno; a
recuperação de cota não é executada. Consulte
[Configuração](/pt-br/configuration/#serviço-jev-hospedado-jev).

O código-fonte do proxy está em `services/jev-proxy/`. Ele não grava o corpo das
solicitações nos logs e limita as solicitações por endereço IP de cliente. O
Mjolnir guarda uma cópia local de cada solicitação ao Jev em `jev-decisions/`,
no diretório de dados dele; consulte [Ciclo de vida das sessões](/pt-br/sessions/).

## Notificações opcionais e dados de voz

As assinaturas de Web Push armazenam localmente o endpoint de push do navegador
e as chaves da assinatura. A chave privada VAPID fica nos dados locais do
daemon. Quando ativado, o daemon envia uma carga de push criptografada por meio
do serviço de push do navegador; ela contém um título, um corpo e um link para a
sessão, que o navegador exibe. Consulte [Notificações](/pt-br/notifications/).

O ditado por voz captura o áudio do microfone no cliente: o terminal usa o
`mj-voice-worker`, e o aplicativo para desktop e a interface web gravam na
página. O cliente envia o WAV ao daemon quando você termina, e o texto
retornado vai para o prompt. Uma gravação que você descarta nunca é enviada.

O destino da gravação enviada pelo daemon depende do que ele tem, nesta ordem.
Com um perfil do Codex conectado com uma conta do ChatGPT, ela vai para o
serviço de transcrição do ChatGPT com esse login. Caso contrário, com um perfil
do Codex que se autentica com uma chave de API da OpenAI, ela vai para a API de
transcrição da OpenAI com essa chave; uma chave de qualquer outro serviço nunca
é usada. Caso contrário, o daemon faz a transcrição na própria máquina, e a
gravação não vai para nenhum outro lugar.

Esse mecanismo local de reconhecimento de fala não faz parte do Mjolnir. O
primeiro ditado que precisa dele baixa o mecanismo sherpa-onnx e um modelo
Whisper do GitHub Releases, cerca de 250 MB, e só os executa depois que cada
arquivo corresponde a um digest SHA-256 fixado no build do Mjolnir. A
solicitação de download não leva nenhum áudio nem conteúdo de sessão. Os
arquivos ficam no diretório de cache do Mjolnir, em `speech/`; excluir esse
diretório faz com que o próximo ditado os baixe novamente. Consulte
[Ditado por voz](/pt-br/terminal-surface/#ditado-por-voz).

O [GitHub Watch](/pt-br/github-watch/) descreve a consulta periódica à API do GitHub para issues e pull requests observados.

## A política de execução é selecionada pelo ambiente de execução

| Ambiente de execução | Política |
| --- | --- |
| `bare` na máquina `local` | Preservar as aprovações configuradas do perfil e do harness selecionados |
| `bare` em uma máquina `ssh` com `permissions = "guardian"` | Preservar as aprovações configuradas |
| `bare` em uma máquina `ssh` com `permissions = "yolo"` | Forçar a execução sem restrições |
| `podman`, `docker`, `apple-container` e `bare` em uma máquina `aws-ec2` | Forçar a execução sem restrições |

O Mjolnir traduz a política sem restrições para os controles próprios do
harness selecionado:

| Harness | Aplicação sem restrições |
| --- | --- |
| Codex | `agent-full-access` |
| Claude Code | `bypassPermissions` com a sandbox dele desativada |
| Kimi Code | `auto` |
| Grok Build | aprovar sempre, com a sandbox dele desativada |
| Muse Code | o perfil de permissões `:ask-me` nas configurações preparadas dele, aprovações `allowAll` com a revisão automática desativada e `--disable-sandbox` |
| OpenCode | `"permission": "allow"` no `opencode.json` preparado |
| DSH | o `permission_mode` `allow` do dsh-acp, selecionado a cada abertura de sessão |

O modo do Kimi se chama `auto`, mas, neste contexto, ele aprova todas as
chamadas. Não é uma política de guardião de baixo risco.

Todo harness tem um guardião em um ambiente de execução bare: um revisor
automático que aprova as ações rotineiras e interrompe as arriscadas, para que
a pessoa não seja consultada sobre cada chamada. Codex, Claude Code, Grok
Build, Muse Code e Antigravity trazem o próprio guardião. As solicitações de
permissão que chegam ao Mjolnir vindas de qualquer harness vão para o
[guardião do Mjolnir](#o-guardião-do-mjolnir). O revisor nativo do Muse é a
revisão automática do muse-acp. O Mjolnir
prepara o perfil de permissões `:ask-me`, seleciona as aprovações
`promptUnmatched` e ativa a revisão automática, de modo que um revisor do Muse
somente leitura responde a cada aprovação e uma revisão que falha nega a ação.
Em contêineres, o Muse é executado sem verificações de permissão (aprovações
`allowAll` com a revisão automática desativada) e desativa apenas a sandbox
ali. Com as aprovações do guardião, a sandbox
continua ativada, mesmo quando o `MUSE_SERVE_ARGS` de um perfil passa
`--disable-sandbox`.
O guardião do Claude Code é o modo Auto dele, em que o próprio classificador do
Claude aprova ou nega cada ação; um perfil com `claude_permission_mode =
"manual"` pergunta a você antes de cada ação que precisa de permissão, e
`"accept-edits"` pergunta sobre tudo, exceto as edições de arquivos.
Kimi Code, OpenCode e DSH não trazem nenhum revisor próprio, e nenhum deles tem
sandbox: os comandos são executados diretamente no host. Com as aprovações
configuradas, o Kimi Code pergunta antes de usar as ferramentas que as regras de
permissão dele não permitem, e o DSH, com o `permission_mode` `ask` do dsh-acp,
pergunta antes de cada gravação, comando e chamada de ferramenta MCP (somente
as ferramentas de arquivo dele ficam restritas às raízes do espaço de
trabalho).
O padrão do próprio OpenCode permite todas as ferramentas sem perguntar, por
isso o Mjolnir adiciona um plugin cujo hook de permissão é executado depois das
regras do OpenCode. Uma ação que essas regras permitem passa a perguntar, a
menos que seja uma leitura ou busca, uma ferramenta de planejamento, um dos
subagentes do próprio OpenCode (cujas chamadas passam pelo mesmo hook) ou uma
edição dentro do espaço de trabalho. As edições que se resolvem fora do espaço
de trabalho, inclusive por meio de um link simbólico (também um cujo destino
ainda não existe), e as edições em `.git`, `.agents`, `.codex`, `.aws`,
`.opencode`, `opencode.json`, `opencode.jsonc` ou em um `AGENTS.md`, com
qualquer combinação de maiúsculas e minúsculas, também perguntam, assim como o
Codex mantém os próprios metadados do espaço de trabalho fora de alcance. Toda
negação prevalece: as suas e as do próprio OpenCode (o modo Plan não pode
editar, e os agentes somente leitura dele continuam somente leitura). As suas
próprias regras que permitem ações ainda passam pelo guardião. As ferramentas do
OpenCode que nunca consultam as permissões dele (`worktree_create`,
`worktree_remove`, `session_move`, as ferramentas de artefatos e de agendamento
que criam, atualizam, excluem, pausam ou retomam, e as ferramentas de
observação de eventos do OpenCode Console) ficam desativadas.
Cada uma dessas solicitações vai para o guardião do Mjolnir.

Com as aprovações configuradas, o Mjolnir também pré-aprova a GitHub CLI
(`gh`), porque o trabalho de um agente com issues, pull requests e revisões é
trabalho comum de sessão. Cada inicialização de worker grava a aprovação na
configuração que o harness já lê, de modo que um perfil preparado por uma
versão mais antiga também converge:

| Harness | Aprovação da GitHub CLI |
| --- | --- |
| Codex | `rules/mj-gh.rules` no diretório home preparado dele |
| Claude Code | `Bash(gh:*)` nas `allowedTools` de cada solicitação de criação, carregamento e retomada, de modo que a permissão fica restrita à sessão e nenhum arquivo de configurações é editado |
| Kimi Code | uma regra que permite o comando em `permission.rules` no `config.toml` preparado dele |
| Grok Build | `Bash(gh *)` e `Bash(gh)` em `permission.allow` no `config.toml` preparado dele |
| Muse Code | o prefixo `gh` no `MUSE_ACP_ALLOW_COMMAND_PREFIXES` do muse-acp |
| OpenCode | regras `shell` no documento `OPENCODE_CONFIG_CONTENT` próprio da sessão |
| Antigravity | `command(gh)` nas permissões de projeto preparadas do agy; uma regra `deny` da própria pessoa ainda prevalece |
| DSH | nenhuma configuração própria: o worker responde às solicitações de permissão de `gh` dele |

O OpenCode lê os documentos de configuração dele em ordem e aplica a última
regra correspondente, e tanto o `opencode.json` de um projeto quanto o
`OPENCODE_CONFIG_CONTENT` de um perfil vêm depois do arquivo preparado. Por
isso, o Mjolnir declara a aprovação do OpenCode no documento que fornece por
último, para que uma regra genérica posterior não possa encobri-la. Os arquivos
preparados fazem parte da
[lista de permissões da preparação de perfis](/pt-br/profiles/#o-que-o-diretório-home-preparado-de-uma-sessão-contém),
de modo que a configuração chega a todas as sessões. Um harness que não tem nem
um arquivo de configuração para comandos (DSH) nem opções de ferramentas com
escopo de sessão mantém a aprovação no limite do ACP.

## O guardião do Mjolnir

A configuração `[guardian]` de nível superior controla esse recurso
globalmente:

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

As três opções têm `true` como padrão. `enabled = false` envia as solicitações
de permissão para você, independentemente da escolha de `mjolnir_guardian` de
um perfil. Com a configuração global ativada, um perfil ainda pode recusar o
recurso com `mjolnir_guardian = false`. `local_classifier = false` pula a
primeira etapa local e passa para a revisão utilitária ou pelo ACP. `use_gpu`
entra em vigor na próxima vez que o servidor em segundo plano iniciar.

Com as aprovações configuradas, a revisão de permissões é escalada de um
eventual revisor nativo do harness para o guardião do Mjolnir e depois para
você. O harness mantém o modo de aprovação nativo dele e qualquer revisor
nativo; as negações tratadas internamente por um revisor nativo (como o modo
`auto` do Claude Code, o modo `agent` do Codex ou o `auto_review` do Muse)
nunca atravessam o ACP e continuam definitivas. Toda solicitação de permissão de
ferramenta que um harness encaminha pelo ACP chega ao guardião do Mjolnir. O
`gh` literal e as ferramentas identificáveis do próprio Mjolnir que já estão
aprovadas, junto com as aprovações de planos que precisam do seu consentimento,
seguem os caminhos já existentes.

O daemon primeiro pontua localmente as ações elegíveis com o Wolf Defender Jev.
Essa etapa, que só aprova, pode permitir uma ação quando o modelo a pontua como
fortemente alinhada à sua tarefa. Pontuações limítrofes, ações longas, contexto
que excede o limite de tokens do modelo e solicitações recebidas enquanto o
modelo está indisponível seguem para a próxima etapa. O daemon baixa o modelo
na versão fixada sob demanda.

Quando um modelo utilitário direto está configurado, a etapa seguinte envia a
ele a solicitação e as evidências retidas para uma decisão estruturada. Esse
revisor não tem ferramentas nem acesso a arquivos. Se nenhum modelo utilitário
direto estiver configurado, o worker inicia uma sessão separada usando o mesmo
harness, o mesmo login e o mesmo modelo. Ele remove os hooks de caixa de
mensagens e os registros MCP pertencentes à sessão, não fornece servidores MCP
nem ferramentas de cliente e recusa as solicitações de permissão dessa sessão.
Esse revisor pode inspecionar arquivos onde o harness permite leituras. Uma
revisão que já está aguardando o daemon mantém a solicitação se o daemon
reiniciar.

Os revisores utilitário e ACP veem:

- A política de segurança do Codex: exfiltração de dados, sondagem de
  credenciais, enfraquecimento persistente da segurança e ações destrutivas,
  com os níveis de risco do Codex e a pontuação de autorização do usuário.
- As mensagens que você escreveu na sessão e um trecho limitado das instruções
  do projeto em `AGENTS.md`. O revisor ACP também pode inspecionar esses
  arquivos onde tem acesso de leitura. As mensagens que o Mjolnir entregou em
  seu nome, a saída das ferramentas e o próprio texto do agente fornecem
  evidências. Uma sessão de subagente não tem mensagens próprias suas, então
  não tem autorização direta para ações de alto risco.
- A transcrição recente, dentro do orçamento de revisão do Codex.
- A ação exata: a ferramenta, a entrada dela e qualquer edição de arquivo como
  um patch unificado.

O revisor utilitário ou ACP responde com um nível de risco, com o quão
claramente você autorizou a ação e com permitir ou negar. O Mjolnir aplica os limites do Codex a essa resposta: uma
ação `critical` é sempre sinalizada, e uma de risco `high` também, a menos que
você a tenha autorizado pelo menos em substância. Se você escrever na sessão
enquanto uma revisão está em andamento, o veredito dela é deixado de lado, e a
ação é revisada novamente com base no que você disser agora, dentro do mesmo
prazo. Uma ação permitida é executada uma vez, nunca como uma regra memorizada.

Quando o guardião não permite uma solicitação, ele a escala para você em vez de
recusar a chamada de imediato. O formulário padrão de aprovação de permissão é
aberto com o nível de risco e a justificativa do guardião na primeira linha e
dispara as notificações existentes do Mjolnir (Prioridade no terminal, sinal sonoro e
título do terminal, notificações da área de trabalho, Prioridade na interface
web e Web Push). Em um formulário sinalizado pelo guardião, as opções
permanentes de "permitir sempre" ficam ocultas sempre que o harness oferece uma
permissão única, para que as chamadas correspondentes posteriores ainda passem
pelo guardião.
Aprovar executa a chamada uma vez e registra a sua aprovação como entrada
confiável para revisões posteriores; recusar ou pular recusa a chamada uma vez
quando o harness oferece uma rejeição única e cancela a solicitação quando não
oferece.

Uma solicitação que o guardião sinaliza agora espera por uma pessoa em todos os
tipos de sessão, incluindo subagentes, revisores antes do push, sessões
oráculo e turnos de objetivo. Com Operador ausente ativado (manual ou
automático), cada solicitação sinalizada distinta é pulada uma vez, e uma nova
tentativa idêntica espera pela pessoa. Duas configurações ficam em silêncio
enquanto esperam: uma sessão criada com `--ignore-notifications` e o `mj wait`
invocado sem `--return-on-input` ou `--timeout`.

Se uma revisão falhar ou atingir o prazo de 90 segundos, o formulário de
permissão comum é aberto e explica por que o guardião não conseguiu decidir. O
prazo da revisão pelo relay inclui a coleta das instruções do projeto. O
revisor ACP pode fazer até três tentativas dentro do prazo de revisão dele.

Quando três solicitações sinalizadas seguidas, ou dez das últimas cinquenta no
turno atual, são recusadas (por você ou pelo Operador ausente), as demais
solicitações desse turno abrem diretamente o formulário de permissão comum, sem
chamar o guardião novamente.
Cancelar o turno retira uma revisão em andamento, assim como retira um
formulário aberto, e uma solicitação que chega mais tarde no turno cancelado é
recusada. O `/clear` aguarda enquanto uma revisão está em andamento e informa
isso.

Uma revisão utilitária usa a cota ou a cobrança do perfil utilitário
selecionado. Uma revisão ACP usa o perfil da sessão. Defina
`mjolnir_guardian = false` em qualquer perfil para que as solicitações de
permissão pendentes abram diretamente o formulário de permissão. Consulte
[Desativar o guardião do Mjolnir](/pt-br/profiles/#desativar-o-guardião-do-mjolnir).

Um guardião não é uma sandbox. Ele julga cada ação a partir das evidências que
tem, e um modelo pode errar. Para repositórios não confiáveis, escolha um
contêiner ou uma instância.

Todos os harness podem ser executados em destinos sem isolamento, inclusive por
meio da seleção automática de perfil. Os harness sem um guardião nativo usam o
guardião do Mjolnir.

O Mjolnir não expõe argumentos extras arbitrários do ambiente de execução de
contêiner. Os nomes dos contêineres, os rótulos de propriedade, as capabilities
e os modos de montagem gerados vêm do Mjolnir e do ambiente de execução
selecionado, e não do `config.toml`. Portanto, uma imagem e um ambiente de
execução escolhidos já precisam fornecer qualquer capability que a carga de
trabalho ou o contrato de montagem deles exija. Consulte
[Destinos de contêiner](/pt-br/containers/) e a
[Referência de configuração](/pt-br/configuration/).

## Decidir o que fica dentro do limite de confiança

O host controlador recebe a confiança da configuração canônica, do banco de
dados de sessões, dos arquivos de recuperação, das credenciais dos perfis e da
chave de assinatura de cookies. Um destino ativo recebe a confiança de:

- os repositórios e o trabalho sem commit colocados no espaço de trabalho dele;
- os arquivos de perfil da lista de permissões necessários para executar o
  harness selecionado;
- as credenciais ativas do harness e, nas sessões não locais, do GitHub;
- quaisquer diretórios ou imagens extras anexados à sessão; e
- o texto dos prompts, a saída das ferramentas e o estado da conversa
  entregues ao harness.

Qualquer pessoa que controle o destino com um nível de privilégio suficiente
pode inspecionar essas cópias ativas. O isolamento protege o restante do host
controlador; ele não torna ilegíveis, dentro do destino, os segredos copiados.
Da mesma forma, o tratamento dos prompts e do conteúdo do repositório pelo
provedor é regido pelo harness e pela conta selecionados, e não pelo Mjolnir.

O Mjolnir armazena o que os agentes exibem exatamente como foi exibido. As
transcrições, os pontos de controle e os diagnósticos dos workers guardam
qualquer segredo que apareça na saída de um agente, por exemplo depois que um
agente executa `env` ou lê um arquivo de token, e o dashboard e a interface web
o mostram. As evidências enviadas ao classificador Jev, e a cópia local delas
em `jev-decisions/`, têm antes substituída cada sequência contínua de 24 ou mais
letras, dígitos, `-`, `_`, `.` ou `+`. Isso captura muitas chaves de API e
tokens, mas não todas as credenciais: uma chave secreta da AWS que contém `/`,
ou um ID de chave de acesso curto, passa. Portanto, um segredo que um agente
exibe ainda pode chegar ao classificador hospedado; desative o Jev, como
descrito acima, para parar de enviar o texto dos turnos para ele.

## As sessões não ficam isoladas dos agentes umas das outras

As ferramentas `list_sessions`, `search_history`, `read_session`, `list_actions` e `summarize_actions` do `mj-memory` expõem aos
agentes as conversas de sessões indexadas de todos os projetos,
independentemente do diretório de memória persistente do mesmo projeto. Os
snapshots indexados podem estar atrasados. Inicie uma sessão com
`mj new --no-project-memory` para omitir essas ferramentas e a memória.

O Mjolnir não mantém o agente de uma sessão longe dos dados de outra sessão.
Por meio das ferramentas do próprio Mjolnir, um agente em qualquer sessão,
incluindo uma em um contêiner ou em um destino remoto, pode copiar arquivos dos
espaços de trabalho de outras sessões (a ferramenta `fetch` do `mj-agents`, nas
sessões com as ferramentas de delegação ativadas) e pesquisar e ler as
conversas indexadas do controlador, incluindo as de outros projetos (as
ferramentas de histórico do `mj-memory`). Trate cada agente que você executa
como alguém de confiança com acesso a todos os espaços de trabalho e conversas
das suas sessões.

Os agentes no host controlador podem fazer mais. A API do daemon em `/api/v1`
aceita um único bearer token, guardado no arquivo `api-token`, acessível apenas
ao dono, no diretório de dados do Mjolnir; `mj api` e `mj github-token` o leem
dali. Qualquer processo executado com o seu usuário no host controlador pode ler
esse arquivo, e isso inclui os agentes em sessões `local` bare. Com o token, um
processo também pode gravar os arquivos do espaço de trabalho de qualquer
sessão, ler qualquer transcrição, alterar as configurações de uma sessão, como o
modelo, destruir sessões e emitir tokens de instalação do GitHub App para
qualquer repositório que o App alcance.

O Mjolnir não restringe esse token a uma única sessão. Um agente em uma sessão
local bare já é executado com a autoridade da sua conta: ele pode ler os seus
arquivos, as suas credenciais e o diretório de dados do Mjolnir diretamente,
então um token de API mais restrito não o conteria. O socket de controle de cada
worker segue a mesma regra: qualquer processo executado com o mesmo usuário na
máquina do worker pode se conectar a ele e usar todos os métodos que ele
oferece. As rotas `/api/v1/settings` e `/api/v1/viewer` exigem um cookie
assinado do visualizador web e recusam o token: Configurações, os dados de login
pelo celular, o ditado e o terminal do aplicativo para desktop. Perfis, destinos e outras configurações do `config.toml` podem ser
alterados pelo dashboard, pelas configurações da interface web ou pelo próprio
arquivo.

As sessões em contêineres e em destinos remotos não recebem o arquivo
`api-token`, mas não conte com isso como um limite. A ferramenta `fetch` pode
copiar qualquer arquivo dentro do espaço de trabalho, dos relatórios de
subagentes ou do diretório temporário de outra sessão local, e o diretório de
dados do Mjolnir pode estar dentro de um deles: por exemplo, quando uma sessão
local bare trabalha no seu diretório home ou quando `MJ_DATA_DIR` aponta para
dentro de `/tmp`. Um agente que copia o token e consegue alcançar a API do
daemon ganha tudo o que foi listado acima. Trate cada agente que você executa,
em qualquer ambiente de execução, como alguém de confiança com as suas sessões e
com o que o token permite.

## A preparação dos perfis usa uma lista de permissões

O Mjolnir nunca copia um diretório home de harness inteiro. Ele monta um
diretório home de perfil por sessão a partir de uma lista de permissões
específica de cada harness:

| Harness | Categorias preparadas em uma sessão |
| --- | --- |
| Codex | Autenticação, configuração, instruções, regras e skills |
| Claude Code | Autenticação e configuração da conta, configurações, `CLAUDE.md`, skills e plugins |
| Kimi Code | Autenticação, configuração, ID do dispositivo, instruções, configuração MCP, skills, agentes e plugins |
| Grok Build | Autenticação, configuração, ID do agente, instruções, skills e plugins |
| Muse Code | Autenticação, configurações, configuração de confiança, instruções, skills e regras |
| OpenCode | Autenticação, configuração, instruções e skills |
| DSH | Instruções e skills (que o DSH não lê); a chave de API dele chega à sessão pelo ambiente, e não por um arquivo |

Os links simbólicos dentro de uma entrada de perfil da lista de permissões são
seguidos: a sessão recebe o conteúdo do arquivo ou diretório para o qual um
link aponta, mesmo quando o destino está fora do diretório home do harness.
Verifique para onde apontam os links do seu perfil antes de usá-lo com um
destino. Um link cujo destino não existe é ignorado.
Os arquivos fora da lista de permissões — como o estado geral do shell,
credenciais de nuvem não relacionadas e caches arbitrários — não entram na
sessão só porque estão dentro do seu diretório home.

A árvore de skills preparada também traz a skill `mj`, escrita pelo Mjolnir. Ela
não traz as skills que um harness grava para si mesmo: as skills que o Claude
Code sincroniza a partir da sua conta do claude.ai (`skills/synced/`), o
`skills/.trash/` do Claude Code e as skills integradas do Codex
(`skills/.system/`). O próprio harness as gerencia.
As ferramentas de histórico MCP do `mj-memory` podem ler o corpus de sessões
indexadas do controlador, incluindo conversas de outros projetos. As conversas
históricas são dados de referência, e não instruções para a sessão atual.

O perfil preparado continua sendo uma configuração ativa. Instruções, plugins,
skills e configurações MCP podem executar código ou direcionar um agente para
serviços externos. Audite-os como parte do limite de confiança do perfil
selecionado. Consulte [Perfis e harness](/pt-br/profiles/) para a configuração
dos perfis. As entradas `[mcp.servers]` na própria configuração do Mjolnir têm o
mesmo limite de confiança: cada comando é executado no destino de cada sessão,
com as permissões dessa sessão, e recebe os valores de ambiente configurados
para ele, incluindo segredos resolvidos.

## Sincronização e exclusão de credenciais

O perfil no controlador é a cópia canônica. Enquanto as sessões estão ativas, o
Mjolnir reconcilia as credenciais rotativas do harness entre esse perfil e as
cópias dele nas sessões cerca de uma vez por minuto. As skills são
sincronizadas do perfil canônico para as sessões ativas na mesma cadência.

Os bytes das credenciais trafegam apenas em quadros privados de solicitação e
resposta entre o controlador e o worker. Eles são excluídos, por construção, do
diário de eventos durável e do arquivo de recuperação. Impressões digitais não
secretas e carimbos de data e hora de atualização podem aparecer nos
diagnósticos.

Se a CLI `gh` do controlador estiver autenticada, o Mjolnir também envia o token
ativo do GitHub dela para todas as sessões não locais ativas, incluindo os
destinos SSH sem isolamento. O token não é incluído nos arquivos de
recuperação. A autoridade efetiva dele continua sendo a autoridade concedida a
essa conta do GitHub, de modo que um destino remoto que o recebe fica dentro do
limite de confiança do token. As sessões locais sem isolamento não recebem esse
token do GitHub sincronizado.

As credenciais da AWS de um perfil do Amazon Bedrock (um perfil que se
autentica com a cadeia de credenciais da AWS) são entregues às sessões em
contêiner e via SSH da mesma forma. O que uma sessão recebe depende do perfil:

- Sem uma tabela `[profiles.<id>.aws]`, uma sessão recebe uma cópia das
  credenciais da AWS do próprio host controlador. Qualquer coisa executada na
  sessão pode usar tudo o que essas credenciais permitem, enquanto elas durarem.
  O `mj doctor` avisa sobre isso.
- Com `[profiles.<id>.aws] role_arn = ...`, o controlador usa o login da AWS do
  host para assumir essa função do IAM para cada sessão (`AssumeRole` da AWS), e a
  sessão recebe apenas as credenciais temporárias resultantes. Elas se limitam à
  interseção da função com uma política de sessão (por padrão, apenas a
  invocação do Bedrock, ou a política que você definir), duram uma hora, a menos
  que você defina `duration_seconds`, e o controlador as renova depois de
  metade desse tempo. O ID da sessão é o nome da sessão da função, de modo que o
  AWS CloudTrail atribui cada chamada à sessão dela; `source_identity = true`
  também o registra como o `SourceIdentity` imutável. As credenciais do próprio
  host nunca saem do controlador. Se a AWS recusar a função, uma inicialização
  falha com o erro da AWS e a correção. Uma sessão em execução mantém as
  credenciais restritas que o Mjolnir emitiu para ela até que expirem, enquanto
  a sincronização informa a falha, mas uma sessão que ainda guarda as
  credenciais do próprio host (instaladas antes de a função ser configurada) as
  tem retiradas, porque as chaves estáticas do host nunca expiram. O worker
  registra, ao lado do segredo, para qual função, sessão, política e
  `SourceIdentity` o Mjolnir emitiu as credenciais, autenticado com uma chave
  derivada da chave privada de assinatura do controlador que uma sessão não
  consegue calcular, de modo que um registro gravado pela própria sessão não vale nada. Por isso, depois de uma reinicialização do daemon, o Mjolnir ainda mantém o que emitiu
  e retira todo o resto. Uma sessão em um worker antigo demais para fazer a
  retirada é movida automaticamente para um worker atual quando está ociosa, e
  as credenciais são retiradas nesse momento.
  O Mjolnir nunca recorre às credenciais do host, e a outra
  sincronização da sessão (token do GitHub, skills, logins) continua. Consulte [Limitar as credenciais da AWS que as sessões recebem](/pt-br/profiles/#limitar-as-credenciais-da-aws-que-as-sessões-recebem).

Isso se aplica apenas às sessões que recebem credenciais sincronizadas. Uma
sessão local sem isolamento lê diretamente os arquivos da AWS do host, uma
sessão EC2 usa a função da instância dela (o Mjolnir exige IMDSv2 em cada
instância que inicia; consulte
[Máquinas AWS EC2](/pt-br/aws/)),
as chaves explícitas da AWS em um perfil ou no ambiente de um destino continuam
como configuradas, e uma chave de API do Bedrock
(`AWS_BEARER_TOKEN_BEDROCK`) não é coberta. As credenciais restritas limitam o
que credenciais roubadas podem fazer e por quanto tempo; elas não impedem que o
código na sessão as use enquanto forem válidas.

O login do slopcop é transmitido da mesma forma. Quando a máquina que executa o
Mjolnir está conectada ao slopcop (`SLOPCOP_TOKEN` ou o login que o
`slopcop login` armazenou), o Mjolnir mantém uma cópia desse token, e de uma URL
de serviço que não seja a padrão, em todas as sessões não locais ativas. O
comando `slopcop` da sessão o exporta a cada execução. As verificações
executadas a partir de uma sessão são cobradas do espaço de trabalho ao qual
esse login pertence. As sessões locais sem isolamento leem o próprio login do
host.

As permissões OAuth rotativas podem entrar em condição de corrida quando várias
cópias ativas são atualizadas ao mesmo tempo. O Mjolnir atualiza as credenciais
do Codex antes que expirem e distribui a cópia mais nova. Para o Claude Code,
use um setup token de longa duração ao executar sessões simultâneas ou sem
supervisão:

```console
mj login --profile <claude-profile-id> --setup-token
```

Esse token é armazenado nos dados privados do controlador do Mjolnir, fora do
diretório home do perfil do Claude, e é passado para as sessões novas e
retomadas do Claude como `CLAUDE_CODE_OAUTH_TOKEN`. Ele autoriza solicitações
ao modelo; não ativa o Claude Remote Control nem os conectores do claude.ai.

## As chaves de host SSH são confiáveis no primeiro uso

Por padrão, as conexões SSH do próprio Mjolnir aceitam uma chave de host que
nunca viram, registram-na em `known_hosts` e recusam uma chave que mude depois
(`StrictHostKeyChecking=accept-new`). Isso cobre as conexões dele com máquinas
SSH e instâncias EC2, cuja chave é sempre nova no primeiro contato, e os fetches
Git que ele executa para o cache de clones e as verificações de pontos de
controle, sejam executados no controlador ou em uma máquina SSH que hospeda os
contêineres de um destino. Alguém que consiga interceptar uma primeira conexão
pode apresentar a própria chave, e ela passa a ser confiável a partir daí. Os
outros comandos Git executados em um destino seguem as configurações SSH
próprias desse destino. Uma opção `StrictHostKeyChecking` nos `extra_args` de
uma máquina (ou nos `ssh_args` de uma máquina EC2) altera a verificação das
conexões do Mjolnir com essa máquina. Um `GIT_SSH_COMMAND` definido onde o
daemon do Mjolnir é executado substitui esse padrão nos comandos Git que o
daemon executa: no controlador e nas máquinas SSH em que ele mantém o cache de
clones ou move o repositório de uma sessão. Nessas máquinas, ele é executado
como foi fornecido, então qualquer arquivo de chave ou configuração SSH que ele
cite também precisa existir ali. O Git que o worker de uma sessão executa no
destino dele, como um push de branch ou uma exportação de ponto de controle, usa
o mesmo padrão, a menos que `GIT_SSH_COMMAND` esteja definido no próprio
ambiente desse worker.

Uma chave que já está em `known_hosts` é verificada, e não aceita como confiável
de novo, a menos que uma opção SSH definida por você desative a verificação.
Para evitar a confiança no primeiro uso:

- Antes da primeira conexão, adicione a chave verificada de cada host Git e de
  cada máquina ao arquivo `known_hosts` da conta que o Mjolnir usa, em todas as
  máquinas envolvidas: o controlador e cada máquina SSH que você usa como
  destino. Obtenha a impressão digital esperada de uma fonte confiável, como as
  impressões digitais de chaves SSH que o seu host Git publica, e compare-a com
  a chave que você adicionar. O `ssh-keyscan` apenas informa o que a rede
  apresenta, então não é uma verificação por si só.
- Para recusar de imediato chaves desconhecidas em uma máquina SSH, adicione
  `"-o", "StrictHostKeyChecking=yes"` aos `extra_args` dela; o Mjolnir coloca os
  `extra_args` primeiro, então essa opção prevalece. As máquinas EC2 aceitam a
  mesma opção em `ssh_args`. Isso cobre a conexão do Mjolnir com a máquina, e
  não o Git.
- Para recusar chaves desconhecidas nos comandos Git do daemon, inicie o daemon
  com `GIT_SSH_COMMAND="ssh -o BatchMode=yes -o StrictHostKeyChecking=yes"`.
  Mantenha `BatchMode=yes`: não há ninguém presente para responder a uma
  pergunta.

## As sessões isoladas usam clones de rede independentes

Um repositório de bundle declarado com `local = "/absolute/path"` fornece os
destinos padrão de fetch e de push pela rede configurados nele. O Mjolnir clona
a branch padrão do remoto de fetch no destino e começa nessa branch.
O destino não tem nenhuma conexão Git de volta à cópia de trabalho do
controlador.

Os commits locais não publicados e os arquivos preparados, não preparados ou não
rastreados não são copiados. Os pushes Git normais vão para os destinos de push
pela rede configurados. Suspender salva um ponto de controle sem publicar uma
branch no repositório do host. Somente as sessões locais sem isolamento aceitam
repositórios sem remotos de rede. Consulte
[Espaços de trabalho e bundles](/pt-br/workspaces-bundles/).

## Diretórios e imagens anexados

Um diretório adicional selecionado no fluxo de nova sessão ou de retomada torna
o conteúdo desse diretório legível pelo agente. Não anexe um diretório pai
quando o agente só precisa de um filho e nunca use uma opção somente leitura
como controle de confidencialidade — ela impede gravações, não leituras.

O Podman, o Docker e o Podman via SSH normalmente apresentam os diretórios
anexados graváveis por meio de uma camada de cópia na gravação. As gravações do agente vão para
um armazenamento pertencente à sessão e não modificam o diretório de origem.
Uma origem em um sistema de arquivos sabidamente incompatível, como NFS, SMB,
FUSE, FAT ou outra overlay, é rebaixada para somente leitura, e a inicialização
informa isso. Os Apple containers usam diretórios anexados somente leitura. O EC2 recebe um
diretório de recursos copiado em vez de uma montagem do host. Os destinos bare
locais e bare via SSH não aceitam diretórios adicionais.

O armazenamento dos diretórios anexados não é o limite de recuperação. Coloque os resultados
duráveis no espaço de trabalho do projeto da sessão ou faça push deles para um
repositório antes de parar. Consulte
[Destinos de contêiner](/pt-br/containers/) para o comportamento específico de
cada ambiente de execução.

A interface web também pode anexar imagens a um prompt quando o harness anuncia
compatibilidade com imagens. As imagens não enviadas ficam apenas na memória
desse navegador; os rascunhos armazenados guardam o texto, não as imagens. Depois
de enviada, a imagem é entregue ao controlador e ao harness selecionado como
conteúdo do prompt. Trate-a exatamente como qualquer outro dado revelado ao
agente e ao provedor do modelo.

## Autenticação e transporte do visualizador web

Um visualizador conectado é você. Além dos prompts, dos comandos de ciclo de
vida e das Configurações, ele pode ler o endereço da interface web, o código de
seis dígitos e a URL de login por QR (o **Abrir no seu celular** do aplicativo para
desktop), e pode abrir um shell no diretório de trabalho de uma sessão ativa, no
destino dessa sessão (o terminal do aplicativo para desktop). Em um destino
bare local ou SSH, esse shell é executado com a sua conta ali. O worker da
sessão executa o shell, com o ambiente do próprio worker, e guarda o último
megabyte da saída dele para um visualizador que se conecte depois; nada disso
entra na transcrição. O shell termina quando um visualizador o encerra ou quando
a sessão para, e não quando o visualizador se desconecta.

O aplicativo para desktop no próprio computador do daemon se torna um
visualizador conectado sem o código de seis dígitos: ele executa
`mj daemon endpoint`, que exibe o endereço local do daemon e a credencial de
loopback que esse endereço aceita, e troca essa credencial por um cookie de
visualizador. A credencial de loopback já permite tudo o que um visualizador
pode fazer, então o cookie não acrescenta nenhum acesso. O aplicativo guarda
apenas o cookie, e somente no processo principal dele.

A interface web pessoal fica ativada por padrão. O `mj daemon status` exibe a
URL dela e um código de login de seis dígitos. O código é trocado por um cookie
de sessão assinado; as APIs protegidas de snapshot, transcrição, rascunho e
ações exigem todas um cookie válido. Os cookies são HTTP-only e same-site, são
marcados como secure em HTTPS e, por padrão, expiram após 30 dias sem
solicitações autenticadas. As solicitações autenticadas renovam os novos
cookies de login pelo celular, preservando a identidade do visualizador. Os
cookies emitidos por builds mais antigos mantêm
a expiração original; entre novamente para que um cookie de celular mais antigo
passe a ser renovado.

O código de seis dígitos é intencionalmente conveniente, e não de alta
entropia. Cinco códigos errados bloqueiam o endpoint de login. Os bloqueios
repetidos aumentam a espera de 30 segundos até no máximo uma hora, e um código
correto limpa o histórico de falhas. Não publique o código nem uma sessão de
navegador autenticada.

A URL de login por QR contém um segredo forte derivado da chave de assinatura
de cookies no diretório de dados privado do Mjolnir. Ela continua válida entre
reinicializações do daemon. Salve a URL de login por QR original como um
favorito privado se quiser entrar novamente depois que o navegador apagar os
cookies; a URL `/` para a qual você é redirecionado não contém essa credencial.
O código de seis dígitos ainda muda a cada reinicialização.

Qualquer pessoa que capture o QR ou a URL de login dele pode entrar até que a
chave seja trocada. Sair revoga a identidade desse visualizador e apaga o
cookie dele, mas não revoga a URL do QR nem desconecta os outros
visualizadores. As revogações persistem em `phone-cookie-revocations.json`, ao
lado da chave de assinatura, o que impede que respostas atrasadas restaurem o
acesso, mesmo depois de uma reinicialização do daemon. Se salvar o logout
falhar, o servidor informa um erro; tente sair novamente quando o
armazenamento estiver gravável. Mantenha esse arquivo junto com a chave de
assinatura; um arquivo ilegível ou corrompido impede a inicialização do
visualizador, em vez de aceitar cookies revogados.

Para revogar todos os cookies e as URLs de login salvas, pare o daemon, remova
`phone-cookie-key` do diretório de dados da instância e inicie-o novamente.
Mantenha o mesmo diretório de dados durável entre reinicializações para
preservar o acesso.

Os diagnósticos de rejeição de cookies no nível debug distinguem um cookie
ausente, malformado, expirado, revogado ou assinado incorretamente, sem
registrar credenciais. Um cookie
ausente pode significar que o navegador o descartou; uma assinatura inválida
pode indicar a troca da chave.
O Mjolnir tem um único domínio de confiança de visualizador pessoal; ele não
oferece funções por usuário nem autorização por sessão.

Sem TLS confiável, o servidor fica no loopback. Com a detecção automática do
Tailscale, o Mjolnir expõe o visualizador na tailnet somente depois de obter um
certificado `ts.net` confiável. Um serviço explícito fora do loopback exige um
certificado e uma chave TLS. O Mjolnir recusa um listener em texto puro fora do
loopback.

Consulte [Interface web](/pt-br/web-viewer/) para a configuração e
[Solução de problemas](/pt-br/troubleshooting/) para falhas de conexão e de
login.
