---
title: Referência da API HTTP
description: Conduzir sessões do Mjolnir a partir de outro programa com as rotas /api/v1 documentadas, a autenticação por token bearer e os subcomandos mj construídos sobre elas.
sourceHash: "0cfb2e6b0440"
---

O daemon do Mjolnir serve uma API HTTP documentada ao lado do visualizador web.
Ela existe para que outro programa — um agente orquestrador, um script, um job
de CI — possa executar uma sessão como subagente: iniciá-la com um prompt,
bloquear até que o turno termine, ler um resultado estruturado, enviar o
próximo prompt, paginar a transcrição e extrair o trabalho como um diff, um
arquivo, uma branch enviada por push ou um bundle git.

Os subcomandos `mj` da [referência da CLI](/pt-br/cli-reference/#conduzir-uma-sessão-a-partir-de-outro-agente)
são clientes simples dessas rotas. Use-os quando puder; use as rotas
diretamente quando quem chama não for um shell.

O visualizador web compartilha o roteador `/api/v1` e usa um cookie de
visualizador assinado. As rotas documentadas aqui são o contrato estável da API.

## Encontrar o URL e o token

```console
mj api-info
```

Ele exibe o URL base e a versão do contrato. O `mj api-token` exibe
explicitamente o token bearer para clientes externos:

```text
base url   http://127.0.0.1:3765/api/v1
version    Mjolnir API 1
```

A API é servida pelo listener do visualizador web, portanto segue a seção
`[phone]` do `config.toml`. Por padrão, esse é um endereço de loopback
acessível apenas a partir desta máquina. Quando a detecção do Tailscale tem
sucesso, as mesmas rotas também ficam acessíveis pela sua tailnet, no endereço
`https://…ts.net:PORT` que o visualizador anuncia. A API não é servida quando o
visualizador está desativado; nesse caso, o `mj api-info` avisa isso, e o
`mj daemon status` informa o estado do visualizador.

## Autenticar

Envie o token como um token bearer:

```console
curl -sS -H "Authorization: Bearer $(mj api-token)" \
  http://127.0.0.1:3765/api/v1/sessions
```

- O arquivo do token é criado com o modo 0600 quando o visualizador é iniciado
  pela primeira vez e sobrevive às reinicializações do daemon.
- Exclua o arquivo e reinicie o daemon para trocar o token. O token antigo
  deixa de funcionar imediatamente; nada mais muda.
- Um navegador que já entrou no visualizador pode chamar essas rotas com o
  cookie de sessão do visualizador, que é como uma página servida pelo
  visualizador consegue alcançá-las sem um segundo segredo.

Sem nenhuma das duas credenciais, todas as rotas respondem `401` com o corpo de
erro habitual.

## Cabeçalho de versão

Todas as respostas, incluindo as `401`, trazem:

```text
Mj-Api-Version: 1
Cache-Control: no-store
```

Verifique o cabeçalho antes de analisar um corpo. Uma resposta sem ele não veio
desta API; uma resposta que indica outra versão principal fala um contrato que
o seu cliente não conhece. O `mj` recusa os dois casos.

## Erros

Uma falha é um objeto JSON com uma frase em `error`:

```json
{ "error": "this session cannot take a prompt right now" }
```

Algumas recusas também trazem um `code` que indica o motivo, para que um
cliente possa acrescentar uma orientação adequada à própria interface. A frase
não menciona nenhuma interface. Por exemplo,
`subagent_choice_unavailable` significa que uma nova sessão pediu um modelo ou um esforço de
subagente global por tipo de tarefa que nenhum perfil ativado oferece.

| Status | Significado |
| --- | --- |
| `400` | A solicitação estava malformada: um prompt vazio, um tempo limite fora do intervalo de 1 a 3.600 segundos, um caminho de arquivo absoluto ou que contém `..`. |
| `401` | Nenhum token bearer e nenhum cookie de visualizador válido. |
| `404` | A sessão não existe, ou não há transcrição registrada para ela. |
| `409` | A sessão não pode fazer isso agora: sem capacidade de prompt, sem destino ativo, um turno ainda em execução, nenhum commit para o bundle, nenhuma base registrada para um diff, nenhum remoto de push configurado. |
| `500` | A operação foi tentada e falhou. A mensagem diz o que falhou. |
| `503` | O daemon está sendo encerrado, ou o controlador não está aceitando ações. |

As mensagens são escritas para você, o dono do daemon, e mencionam perfis,
destinos e erros git reais. Trate-as como diagnósticos, não como textos a
comparar.

As rotas de Configurações da interface web e as rotas `/viewer` (detalhes de login do celular, ditado e o terminal do aplicativo para desktop) exigem um cookie de sessão de visualizador autenticado; o token bearer de agente não dá acesso a elas. As rotas do terminal e do dashboard são interfaces de cliente internas e privadas. Algumas rotas de rascunho e de recibo do roteador bearer exigem também a autenticação do terminal, como indicado abaixo.

## Rotas

### Obter um token de instalação do GitHub App

```text
GET /api/v1/github-token?owner=acme
GET /api/v1/github-token?repo=acme/project&repo=acme/tools
```

O cliente autenticado do daemon recebe um token de instalação válido no
momento para o GitHub App configurado. Um proprietário seleciona a instalação
dele e retorna um token válido para a instalação inteira. Valores
`repo=OWNER/NAME` repetidos descobrem uma instalação e limitam o token a esses
repositórios. A resposta é `{ "token": "..." }`; trate-a como um segredo e
nunca a registre em log nem a persista. A rota retorna um erro quando nenhum
App está configurado.
O comando [`mj github-token`](/pt-br/cli-reference/#token-do-github-app)
encapsula esta rota.

### Listar espaços de trabalho

```text
GET /api/v1/workspaces
```

```json
{
  "workspaces": [
    {
      "id": "workspace-1",
      "name": "Release work",
      "created_at": "2026-09-11T07:00:00Z",
      "last_opened_at": "2026-09-17T09:12:03Z",
      "session_count": 2
    }
  ]
}
```

Os abertos mais recentemente vêm primeiro, que é a ordem usada pelas abas de
espaços de trabalho do terminal. Uma instância nova responde com uma lista
vazia.

### Criar um espaço de trabalho

```text
POST /api/v1/workspaces
{"name": "Release work"}
```

```json
{
  "workspace": {
    "id": "workspace-1",
    "name": "Release work",
    "created_at": "2026-09-17T09:12:03Z",
    "last_opened_at": "2026-09-17T09:12:03Z",
    "session_count": 0
  }
}
```

O nome é a identidade: os espaços nas pontas são removidos, ele precisa ter de
1 a 64 caracteres sem caracteres de controle e é único sem diferenciar
maiúsculas de minúsculas. Indicar um espaço de trabalho que já existe retorna
esse espaço de trabalho em vez de criar um segundo, portanto um script pode
chamar esta rota antes de cada execução. Um nome inutilizável retorna **400**.

### Listar sessões

```text
GET /api/v1/sessions
```

Por padrão, a lista inclui as sessões de nível superior e os subagentes,
preservando o comportamento original da API. Passe `?all=false` para listar
apenas as sessões de nível superior, ou `?all=true` para pedir explicitamente
todas as sessões. A CLI usa `all=false` por padrão; `mj sessions --all` inclui
os subagentes.

```json
{
  "sessions": [
    {
      "id": "session-1",
      "workspace_id": "workspace-1",
      "title": "add a README line",
      "harness_kind": "claude",
      "profile_id": "profile-1",
      "target_id": "target-1",
      "bundle_id": "bundle-1",
      "state": "Running",
      "lifecycle": "live",
      "chat_phase": "idle",
      "is_idle": true,
      "has_error": false,
      "created_at": "2026-09-11T07:00:00Z",
      "updated_at": "2026-09-11T07:04:21Z"
    }
  ]
}
```

`lifecycle` é um destes: `live`, `starting`, `suspending`, `suspended`,
`failed`. `chat_phase` é um destes: `idle`, `running`, `closing`, `closed`.

O detalhe da sessão e a sessão incorporada nas respostas de espera também
incluem o campo opcional `background_work`, vindo do snapshot atual do worker
conectado. O campo `known` dele é `true` quando o estado em segundo plano está
sincronizado, `false` quando ainda não está sincronizado e `null` quando o
worker não informa essa capacidade. `tasks` contém os registros de tarefas
conhecidos (`id`, `started_at_ms`, `command`, `can_stop`). O campo inteiro é
omitido quando nenhum snapshot conectado está disponível.

Todas as respostas de sessão também incluem `background_tasks`, vindo da
projeção atual do daemon. Cada registro tem `id`, `command`, `started_at_ms` e
`can_stop`. Trate os IDs como opacos ao pedir uma parada.

```text
POST /api/v1/sessions/{session_id}/background-tasks/stop
```

Envie `{"background_task_id":"<opaque task id>"}`. O daemon valida que a
tarefa ainda está presente e pode ser parada, depois espera a confirmação do
worker e responde **202** sem corpo. Uma tarefa que terminou ou não pode ser
parada retorna **409**; um worker indisponível retorna **503**; uma falha de
parada do provedor retorna **500**. Inspecione a sessão novamente para
confirmar que a tarefa terminou.

Um prompt concluído ou uma fase de chat ociosa não comprova que as tarefas em
segundo plano terminaram. No Kimi, um ponto de controle de rotina exige
`known: true` e uma lista de tarefas vazia, além dos pré-requisitos normais de
ponto de controle. Uma exportação de bundle adiada retorna **409** com o
pré-requisito que a bloqueou; as falhas reais de ponto de controle retornam
**500**. Tente novamente depois que o estado se sincronizar e as tarefas
terminarem. A falta de suporte no worker exige um worker atualizado; não
deduza segurança apenas de uma lista vazia.


### Obter uma sessão

```text
GET /api/v1/sessions/{session_id}
```

O mesmo objeto, mais `last_turn_outcome` quando um prompt terminou nela:

```json
{
  "id": "session-1",
  "last_turn_outcome": {
    "command_id": "api-7f3c",
    "accepted_ordinal": 42,
    "turn_start_position": 43,
    "completed_ordinal": 61,
    "completed_at_ms": 1788000000000,
    "outcome": { "kind": "completed", "stop_reason": "end_turn" }
  }
}
```

`outcome.kind` é `completed` com um `stop_reason`, `rejected` com uma
`message` ou `interrupted` com uma `message`. Este campo guarda a evidência
bruta do harness: `completed` significa que o harness retornou, e o
`stop_reason` dele pode informar uma falha. Use `mj wait` ou o resultado
normalizado do evento `turn_ended` para determinar o sucesso. A rota de lista
omite o campo: ela é construída a partir da projeção do dashboard, que não
carrega a identidade do turno.

### Listar as opções de inicialização

```text
GET /api/v1/options
```

```json
{
  "revision": 1790192456730219,
  "profiles": [{ "id": "codex", "harness": "codex" }],
  "targets": [
    {
      "id": "localhost",
      "kind": "local-bare",
      "requires_project_directory": true,
      "availability": "ready",
      "host": "local"
    },
    {
      "id": "docker",
      "kind": "local-docker",
      "requires_project_directory": false,
      "availability": "ready",
      "host": "local"
    }
  ],
  "bundles": [
    {
      "id": "fixture",
      "primary_repository": "fixture",
      "repositories": [{ "id": "fixture", "destination": "fixture" }]
    }
  ],
  "hosts": [
    {
      "id": "local",
      "label": "local",
      "targets": ["docker", "localhost"],
      "stale": false,
      "refreshing": false,
      "has_error": false
    }
  ],
  "default": { "profile_id": "codex", "target_id": "localhost" }
}
```

Esta rota lista os perfis, os destinos e os bundles que uma nova sessão pode
usar, sem ler o `config.toml`. Ela nunca falha.

- `revision` identifica a configuração de onde as listas vieram. Duas
  respostas com a mesma revisão descrevem a mesma configuração.
- `profiles[].harness` é o tipo de harness, como `codex` ou `claude`.
- `targets[].requires_project_directory` é `true` quando o destino precisa de
  um diretório existente (`project_directory` na criação) em vez de um bundle.
  Somente os destinos bare SSH exigem que esse diretório seja um projeto Git.
- `targets[].availability` é `ready` (a última verificação passou), `stale` (a
  leitura é antiga), `unavailable` (a última verificação falhou) ou `unknown`
  (nenhuma verificação ainda, o normal logo depois da inicialização). Um
  destino local Podman, Docker ou Apple container também fica `unavailable`
  quando o mecanismo dele está ausente ou não responde, como o `mj doctor` e o
  dashboard informam. Um destino `unavailable` pode trazer
  `unavailable_reason`, uma frase para uma pessoa.
- `bundles[].repositories[].github` contém um URL Git salvo ou uma forma
  abreviada do GitHub.
- `hosts` tem uma entrada por host que informou capacidade. Ele é omitido
  quando está vazio.
- `default` é o perfil e o destino que uma solicitação de criação usa quando
  não indica nenhum. Ele é omitido quando nenhum padrão foi salvo.

A resposta não contém credenciais, diretórios home dos harness, hosts nem
chaves SSH, ambientes de contêiner, detalhes da AWS nem caminhos do
controlador.

### Criar uma sessão

```text
POST /api/v1/sessions
```

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost",
  "bundle_id": "bundle-1",
  "project_directory": "/home/you/project",
  "branch": "main",
  "base": "origin/main",
  "title": "add a README line",
  "model": "<model-id-from-profile-config>",
  "effort": "high",
  "prompt": "add a README line"
}
```

Quando omitidos, `profile_id` e `target_id` seguem o padrão salvo de
[`GET /api/v1/options`](#listar-as-opções-de-inicialização) ou a única escolha
elegível. Um destino bare precisa de `project_directory` no próprio host. Um
destino isolado precisa de um `bundle_id` ou de um `project_directory` no host
controlador. Com apenas um diretório, uma inicialização isolada encontra ou cria
um bundle a partir do URL de fetch de `origin` ou do único remoto da cópia de
trabalho.

As sessões iniciadas por esta rota não alteram o padrão salvo, a escolha de
subagente memorizada nem o que um formulário de nova sessão pré-seleciona em
seguida. Somente as inicializações interativas (o dashboard, `mj go`,
`mj simple` e o formulário web ou do celular) memorizam as escolhas. O
`mj acp`, os subagentes e as restaurações de arquivo não memorizam.

Quando `model` é informado sem `profile_id`, o Mjolnir verifica todos os
perfis ativados e utilizáveis e escolhe o que oferece exatamente o modelo e,
quando indicado, exatamente o esforço. Ele classifica pela folga de cota
ajustada à renovação de cada janela, usando o perfil padrão salvo para
desempatar. Um perfil que está no momento dentro de uma janela de cota de cinco
horas vem depois da cota incluída sem essa janela e dos perfis cuja cota é
desconhecida, mas antes dos créditos pagos e dos perfis com cobrança por uso,
que cobram cada solicitação; um perfil sem nenhuma janela de cinco horas em
andamento é classificado como qualquer outra assinatura. Uma assinatura que se
sabe estar sem cota para o modelo vem por último. Se nenhum perfil configurado
aceitar essa seleção, a solicitação falha sem alterar o modelo nem o esforço
pedidos. Informar `profile_id` e `model` fixa o perfil e valida o modelo e o
esforço nele.

Quatro campos escolhem onde a sessão começa:

- `at`: um ID completo de objeto de commit em que o espaço de trabalho começa.
  Antes do primeiro prompt, é feito o checkout do repositório principal do
  bundle nesse commit. O HEAD fica destacado, a menos que `branch` seja
  informado. Exige `bundle_id`.
- `branch`: com `at`, o nome de uma nova branch local criada nesse commit. Sem
  `at`, a branch existente cujo checkout é feito em um clone isolado; caso
  contrário, é usado o padrão do remoto.
- `base`: a revisão Git com a qual o `mj diff` compara, quando ela não é `at`.
  O padrão é `at`. Ela não move a cópia de trabalho. Uma sessão de bundle a
  resolve no clone novo, portanto indique um SHA de commit, uma tag ou
  `origin/<branch>`. Para a árvore de trabalho gerenciada de um projeto sem
  isolamento e sem `at`, a árvore de trabalho também começa aqui.
- `no_later_history`: com `at`, dá ao espaço de trabalho apenas `at`, `base` e
  os ancestrais deles. Consulte [Iniciar sem o histórico posterior](#iniciar-sem-o-histórico-posterior).

Para iniciar uma sessão de bundle em um commit exato, em uma nova branch
privada:

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "branch": "town/run-123"
}
```

`at` sempre se aplica ao repositório principal do bundle (o `primary_repo`
configurado dele). Os outros repositórios do bundle começam nos padrões dos
remotos deles. `at` precisa ser um ID completo de objeto de commit, não uma
branch, uma tag, um SHA abreviado nem uma expressão de revisão. O Mjolnir
busca o objeto exato em origin se necessário e recusa um commit indisponível.
Uma branch remota que avança não pode alterar a revisão selecionada.

Com `at`, `branch` cria uma nova branch local sem upstream. A preparação nunca
faz push nem modifica a cópia de trabalho de origem. Branches existentes,
espaços de trabalho com alterações e seleções inválidas falham de forma
visível. `at` não pode ser combinado apenas com `project_directory` nem com
`create_managed_worktree: false`.

### Iniciar sem o histórico posterior

Defina `no_later_history: true` com `at` quando o agente não puder ver os
commits feitos depois de `at`, por exemplo para revisar um pull request como
ele estava:

```json
{
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "builder",
  "bundle_id": "product",
  "at": "0123456789abcdef0123456789abcdef01234567",
  "base": "89abcdef0123456789abcdef0123456789abcdef",
  "branch": "review/pr-670",
  "no_later_history": true
}
```

O espaço de trabalho não é um clone. O Mjolnir executa `git init`, busca `at` e
`base` pelo ID de objeto, o que traz todo o histórico deles e nada posterior, e
faz o checkout de `at`. O espaço de trabalho passa então a conter:

- o histórico completo até `at` e `base`: os dois commits e todos os commits,
  árvores e blobs ancestrais, com os IDs de objeto reais deles. Ele não é
  shallow. `base` não precisa ser um ancestral de `at`; ele é mantido como a
  ref `refs/mj/base`.
- a `branch` que você indicou, ou um HEAD desanexado.
- nenhum remoto `origin`, nenhuma branch de rastreamento remoto, nenhuma tag e
  nenhuma outra ref.

Em destinos de contêiner com um repositório GitHub, o cache de clones não
monta o espelho dele. Ele monta um bundle Git que contém apenas esse mesmo
histórico, e o espaço de trabalho busca a partir dele. Nos outros casos, o
espaço de trabalho busca pela rede.

Requisitos:

- `at` precisa ser informado, e `base`, se informado, precisa ser um ID
  completo de objeto de commit. Não há branches remotas nem tags contra as
  quais resolver um nome.
- O bundle precisa ter um único repositório. Os outros começariam com todo o
  histórico deles.

A retomada e o Move mantêm o limite. Quando restauram o espaço de trabalho a
partir de um ponto de controle, eles o reconstroem a partir do mesmo histórico
mais os commits, as branches, os stashes e as alterações em arquivos
rastreados da própria sessão. Os arquivos não rastreados não são mantidos,
incluindo a parte não rastreada de um stash `git stash -u`, portanto prepare
ou copie os arquivos novos antes. Um Move que mantém o espaço de trabalho
existente mantém tudo o que há nele. Antes que o agente comece de novo, o
Mjolnir remove todos os remotos Git do espaço de trabalho, incluindo um que o
agente tenha adicionado. Depois, verifica que não restou nenhuma branch de
rastreamento remoto nem nenhuma tag, e a retomada ou o Move falha se encontrar
alguma, incluindo uma tag que o agente criou. Outros limites:

- Em um destino bare local, a sessão mantém o próprio espaço de trabalho. Ele
  nunca é colocado em uma cópia de trabalho no host.
- A sessão não pode ser suspensa nem movida enquanto o espaço de trabalho tiver
  submódulos Git inicializados. O Mjolnir se recusa a salvar o ponto de
  controle, porque restaurá-los exigiria o histórico posterior.
- Não é possível exportar trabalho a partir do ponto de controle de uma sessão
  suspensa, porque reconstruir o espaço de trabalho em outro lugar exigiria o
  histórico posterior. Retome a sessão e exporte a partir dela.

O que o agente ainda pode alcançar: isto limita o histórico Git no espaço de
trabalho. Não é um sandbox de rede. O agente ainda pode executar
`git fetch <url>`, chamar a API do GitHub ou o `gh`, ou ler a web, e qualquer
uma dessas ações pode mostrar trabalho posterior. Para dar ao agente uma
revisão posterior de propósito, peça a ele que execute
`git fetch --no-tags <url> <sha>`. Isso busca apenas o commit e os ancestrais
dele. Os diretórios que você anexa com `additional_mounts` não são verificados.

`subagents` define a política de delegação da sessão:

```json
{"subagents": {"mode": "mjolnir"}}
```

Escolha `native` para a delegação do harness, `mjolnir` para filhos
gerenciados pelo Mjolnir ou `none` para desativar a delegação. Quando omitido,
o Mjolnir é o padrão. Se ele não estiver configurado ou estiver indisponível, a
sessão usa `native` onde houver suporte e `none` no Antigravity. A resposta
inclui um `notice` que descreve essa alternativa. Um perfil nomeado do Antigravity recusa uma escolha `native` explícita. Uma política Mjolnir explícita, incluindo uma com `"orchestrators": true`, exige que a delegação do
Mjolnir esteja disponível. A delegação do Mjolnir aceita sessões principais do
Claude, Codex, DSH, OpenCode e Antigravity e exige uma escolha para o tipo simples,
global ou como substituição da sessão. Uma escolha para o tipo sutil é opcional.

```json
{"subagents": {"mode": "mjolnir", "subtle": {"model": "gpt-6-luna", "effort": "max"}}}
```

`straightforward` e `subtle` substituem essas escolhas de tarefa de forma
independente; um tipo omitido usa a escolha global dele. Uma sessão pode
substituir um tipo e usar a configuração global para o outro. Omita `effort`
para usar o padrão do harness; `adaptive` é inválido. O modelo e o esforço
selecionados precisam estar disponíveis nos perfis ativados.
Quando a delegação do Mjolnir é exigida e está indisponível, a resposta é `422`
com o código `subagent_choice_unavailable`.
O Move pode alterar a política explicitamente; a omissão a mantém. As
políticas `none` legadas e as sessões filhas continuam legíveis. Os padrões por
perfil são ignorados.

`oracle_choice` (`{"model": "...", "effort": "..."}`) opcionalmente substitui
o modelo do oráculo somente leitura da sessão ao criar e mover. Quando
`[subagents].oracle` está configurado, todas as sessões que possuem um espaço de
trabalho recebem o oráculo automaticamente. No Move, a omissão mantém a
substituição de modelo da sessão.

`POST /api/v1/sessions/{session_id}/subagents` inicia um filho com `task_name`
e `instructions`. O `task_type` opcional é `straightforward` ou `subtle`; a
omissão usa o tipo simples, para chamadores mais antigos. `subtle` falha com
`409` quando a sessão não tem escolha para o tipo sutil. `working_directory` é opcional.
O daemon resolve a substituição da sessão ou a escolha global de tarefa e
seleciona um perfil ativado pela cota. A criação de subagentes não aceita mais
substituições de `profile_id`, `model` ou `effort`. Sem uma substituição da
sessão, se as escolhas globais deixarem de estar configuradas, a criação falha
com uma mensagem que indica a seção de configuração ausente e a flag da CLI
correspondente.

`review` define o modo de revisão da sessão, substituindo `[review]` nesta
sessão:

```json
{"review": {"mode": "push"}}
{"review": {"mode": "off"}}
```

`review.mode` aceita `off` ou `push`; `turn` é recusado. O campo opcional
`reviewers` define as escolhas de revisores. `off` desativa a revisão na
sessão. Quando `review` é omitido, a sessão segue as configurações globais de
revisores. Consulte
[configurações por sessão](/pt-br/turn-review/#configurações-por-sessão).

`no_project_memory` (booleano, padrão `false`) inicia a sessão sem memória de
projeto: nada da memória de projeto do espaço de trabalho é adicionado ao
contexto do agente, nenhum diretório de memória é oferecido ao harness, e os
subagentes da sessão também não recebem nenhum. As ferramentas de histórico do
`mj-memory` também não são oferecidas. A escolha é armazenada com a sessão e
mantida na retomada e no Move.

`no_github_events` (booleano, padrão `false`) impede que o observador do
GitHub registre a sessão como destino de entrega. Os subagentes herdam a flag.
Esse é o único efeito da flag. O `[github.watch] enabled` global controla a produção de eventos do GitHub independentemente de `[jev]`.

Em um destino de contêiner, a sessão recebe o mesmo limite de CPU e de memória
que o formulário de criação do visualizador seleciona: o tamanho escolhido por
último para esse host ou, caso contrário, 4 CPUs e 8 GiB. Os novos contêineres
precisam de pelo menos 2 CPUs e 4 GiB. `cpus` e `memory_bytes` substituem
qualquer um dos dois:

```json
{"remember_container_size": true, "cpus": 16, "memory_bytes": 68719476736}
```

Um tamanho acima dos totais informados pelo host responde `400`, assim como
qualquer um dos dois campos em um destino que não é de contêiner. A
sobrealocação de CPU é admitida com um aviso. A sobrealocação de RAM também é
admitida no Docker e no Podman, inclusive no macOS. Somente os destinos Apple
`container` recusam a sobrealocação agregada de RAM ou um orçamento de RAM
indisponível ou incompleto: as VMs deles não devolvem a memória liberada ao
macOS. A criação, a retomada e o move compartilham essa política.
Um aviso de criação é retornado no campo opcional `notice`. `remember_container_size` (booleano, padrão `false`) salva o tamanho
selecionado como padrão para esse host físico, sem alterar os padrões salvos
de perfil, destino, inicialização recente ou subagente.

Os valores de política legados `all_models` e `single_model` são lidos como
`mjolnir`; os seletores legados de modelo e de esforço são ignorados. Isso
também se aplica às políticas registradas na retomada e em um Move sem
substituição de política.

A criação da sessão ainda retorna o ID dela antes que a preparação termine.
Espere a sessão ficar pronta ou inspecione a falha dela antes de enviar um
prompt. Estar pronta garante que a preparação verificou o commit, a branch e a
árvore de trabalho limpa selecionados. Os recibos de sessão informam a seleção
inicial imutável como `at`, `branch` e `base`, os mesmos nomes que a
solicitação usa, junto com os IDs da sessão e do bundle. `base` é lido como
`at` quando nenhuma outra base foi indicada. Uma sessão iniciada sem o
histórico posterior também informa `no_later_history: true`. Durante o
provisionamento, esses valores registram a intenção, não o trabalho concluído.
Depois de enviar um prompt ou de retomar um ponto de controle, a cópia de
trabalho atual pode ser diferente: use os metadados de repositório do endpoint
de diff para inspecioná-la. A retomada preserva o trabalho salvo em vez de
voltar à seleção original.

Reutilize os mesmos IDs de bundle e de espaço de trabalho para despachos
sucessivos; cada despacho recebe a própria cópia de trabalho de sessão. Uma
preparação interrompida mantém a sessão e o resultado de falha dela. Tentar a
preparação novamente só pode continuar a mesma seleção em uma cópia de
trabalho inalterada; ela se recusa a sobrescrever trabalho. A limpeza segue a
suspensão/destruição comum de sessões e a política de saída do ACP. Repetir a
criação por HTTP cria uma nova sessão em vez de tentar novamente a anterior.

Todo o resto é opcional. `idempotency_key` não é mais aceito: uma solicitação
que ainda o traz é rejeitada como campo desconhecido.

```json
{ "session_id": "session-1", "turn_id": null }
```

A resposta é `201` assim que o controlador publica um id.
**`turn_id` é null na criação**: provisionar um destino leva minutos, portanto
o primeiro prompt é enviado em segundo plano quando o harness fica pronto,
depois que `model` e `effort` são aplicados. Uma espera na sessão sem um
`turn_id` não responde antes que esse primeiro turno termine e, depois, espera
a sessão se estabilizar.

### Enviar um prompt

```text
POST /api/v1/sessions/{session_id}/prompt
```

```json
{ "text": "now add a test" }
```

```json
{ "turn_id": 57 }
```

A resposta é `202`: o prompt foi aceito, não concluído. `turn_id` é o ordinal
de aceitação do relay, e é ele que o `wait` recebe. Uma sessão que ainda está
iniciando guarda o prompt por até 60 segundos e o aceita quando o worker dela
se conecta. Um `interrupt-turn` enviado durante essa espera retira o prompt:
ele responde `409` e nunca se torna um turno. Qualquer outra sessão que não
possa receber um prompt no momento responde `409`.

Para operações de recuperação, informe um `command_id` opcional (também
disponível como `mj prompt --command-id ID` e `mj message --command-id ID`).
Tentar novamente o comando idêntico com o mesmo ID
retorna o ordinal de aceitação do relay original dele. Mantenha o corpo
inalterado; use um novo ID para um comando diferente. Os clientes comuns podem
omiti-lo.

### Enviar uma mensagem de sessão

```text
POST /api/v1/sessions/{session_id}/message
```

```json
{
  "request_id": "message-1",
  "text": "Please check the retry path.",
  "sender_session_id": "sender-session-1"
}
```

`sender_session_id` é opcional. A CLI o define a partir de `MJ_SESSION_ID`
quando ela está presente.

Sem `sender_session_id`, a mensagem é do usuário, e o daemon a envia como o
prompt do usuário, exatamente como `POST /sessions/{id}/prompt` faz: uma sessão
que ainda está iniciando a guarda, uma sessão ocupada a recebe no turno em
execução ou a coloca na fila, e as mesmas recusas se aplicam. `request_id` é o
ID de comando do prompt, portanto tentar novamente com o mesmo `request_id`
retorna o mesmo turno em vez de enviar um segundo prompt. `{session_id}` pode
ser um ID completo ou um prefixo hexadecimal único de pelo menos 8 caracteres.
A resposta é `202` com o `session_id` completo, `via: "turn"` e o `turn_id` que
o `wait` recebe.

Com `sender_session_id`, o daemon exige que o remetente seja uma sessão de
nível superior existente. Um chamador local autenticado pode usar o ID de outra
sessão de nível superior. A resposta é `202` com `session_id`, `via`
(`mailbox`, `turn` ou `queued`) e um `turn_id` opcional. Uma sessão que ainda
está iniciando aceita a mensagem e responde com `via: "queued"` até que a
inicialização termine. Se a inicialização falhar, o remetente é informado de
que a mensagem não foi entregue. A entrega de mensagens recusa um destinatário
desconhecido, destruído, parado, a própria sessão ou o subagente de outra
sessão. Uma mensagem de caixa de correio entre pares acorda um destinatário
ocioso; os workers com protocolo de relay anterior ao 36 recebem um turno na
fila com o mesmo rótulo de remetente e a mesma instrução de resposta.

Um `/clear` digitado limpa a conversa nativa na mesma sessão e na mesma cópia
de trabalho. A aceitação dele não é a conclusão: observe o evento
`command_ended` e o divisor de contexto na transcrição antes de enviar a nova
tarefa. Um clear rejeitado ou com falha não autoriza redefinir a cópia de
trabalho.

### Cancelar prompts na fila

```text
POST /api/v1/sessions/{session_id}/queued-prompts/clear
```

```json
{ "command_id": "cancel-obsolete-input-1" }
```

O ID é opcional. Isso retorna `202` com o `turn_id` de aceitação do relay,
cancela a entrada na fila e preserva o turno ativo e o ambiente. Na CLI, o
equivalente é `mj clear-queue --session ID [--command-id ID] --json`.
Interrompa um turno ativo separadamente quando necessário.

### Esperar um turno

```text
POST /api/v1/sessions/{session_id}/wait
```

```json
{ "turn_id": 57, "timeout_secs": 600 }
```

Os dois campos são opcionais. `timeout_secs` tem o padrão 600 e não pode
exceder 3600. As duas formas respondem a perguntas diferentes.

- **Com `turn_id`, a espera responde quando esse turno terminou**, e diz como.
  O turno terminou quando o worker parou de trabalhar nesse prompt: ela
  continua esperando enquanto o worker está prestes a reenviar a mesma
  solicitação (uma nova tentativa do servidor, que responde pelo turno quando
  termina), enquanto o Jev ainda está lendo a resposta e enquanto um subagente
  filho ainda deve o relatório dele. Ela não espera nada que inicie um novo
  trabalho: um turno que o agente inicia por conta própria, trabalho em segundo
  plano, uma continuação esperada, um prompt posterior ou um objetivo. Para saber quando o turno do seu prompt terminou, passe o
  `turn_id` dele ou use `mj prompt`.
- **Sem `turn_id`, a espera responde quando a sessão se estabiliza**: o estado
  de atividade do worker é ocioso (o mesmo estado que o dashboard mostra como
  ocioso), nada está na fila, a sessão pode receber um prompt e um primeiro
  prompt entregue na criação já terminou. Isso inclui os turnos que o agente
  inicia por conta própria, portanto esta forma pode esperar muito tempo depois
  que o turno do seu prompt terminou. Depois, ela informa como o turno mais
  recente terminou; uma sessão sem nenhum turno responde `finished`
  imediatamente.

Uma sessão guarda apenas o resultado do turno mais recente, portanto uma espera
no turno 57 que responde tarde pode descrever o turno 61; `turn_id` diz a qual
turno a resposta se refere, e `requested_turn_id` repete o que você pediu. Os
prompts na fila são o motivo pelo qual o id explícito importa: sem ele, o
resultado de um prompt anterior poderia responder por um posterior.

O `wait` informa como o turno indicado terminou, e nada mais. Um erro que a
sessão registrou para alguma ação anterior não relacionada não faz falhar o
turno sobre o qual você perguntou; a espera continua até que esse turno
realmente termine.

Quando a sessão não está ociosa no momento em que a espera responde, `next`
traz o estado de atividade do worker, o mesmo objeto que `activity_state` em
uma sessão, por exemplo
`"next": { "state": "background", "started_at_ms": 1788000000000 }` depois de
um turno que deixou uma compilação em execução. Ele está ausente quando a
sessão está ociosa.

```json
{
  "outcome": "finished",
  "stop_reason": "end_turn",
  "final_message": "I added the line and ran the tests.",
  "turn_id": 57,
  "turn_number": 3,
  "elapsed_ms": 42318,
  "tool_calls": 6,
  "relay": { "state": "connected" },
  "session": { "id": "session-1" }
}
```

Em `mj wait --json` e `mj prompt --json`, o stdout contém a resposta JSON
mesmo quando o comando termina sem sucesso. `finished` e `input_required`
terminam com **0**. `timeout`, `error`, `cancelled`, `quota_limit` e `stopped`
terminam com **1**, com um diagnóstico no stderr. Um tempo esgotado não cancela
o turno. As falhas de transporte ou de autenticação podem não ter resposta
JSON.

Preserve o stdout antes de interpretar o status de saída, por exemplo:

```python
result = subprocess.run(
    ["mj", "wait", "--session", session_id, "--json"],
    capture_output=True, text=True, check=False,
)
if not result.stdout.strip():
    raise RuntimeError(result.stderr)
response = json.loads(result.stdout)
# Handle response["outcome"], including timeout, before deciding whether to retry.
```

| `outcome` | O que aconteceu |
| --- | --- |
| `finished` | O turno foi concluído normalmente. |
| `error` | O turno falhou ou foi rejeitado, a sessão não pôde ser iniciada, ou o harness deu um motivo de parada que o Mjolnir não reconhece. `stop_reason` e `message` dizem qual. |
| `cancelled` | O turno foi cancelado ou interrompido, que é o que o `interrupt-turn` produz. |
| `quota_limit` | A cota de uso informada se esgotou, ou o Jev interpretou a resposta como uma parada por cota. Quando uma recuperação de cota é registrada para o turno, `message` é o aviso dela, haja ou não uma retomada agendada: a retomada é um novo turno. |
| `timeout` | O prazo passou com o turno ainda em execução. Espere novamente com o mesmo `turn_id`. |
| `stopped` | A sessão está suspensa ou falhou, portanto nenhum turno pode terminar nela. `message` traz o motivo registrado pela própria sessão quando há um, como uma retomada que falhou. |

- `turn_number` é a posição deste turno na conversa, contada a partir de um, e
  `elapsed_ms` é quanto tempo ele levou do primeiro item até a última
  alteração. Os dois ficam ausentes quando a espera terminou sem um turno
  concluído. `tool_calls` é quantas chamadas de ferramenta o turno fez, ausente
  no mesmo caso.
- `final_message` é a última mensagem do agente no turno, convertida em texto.
- `diagnostic`, quando disponível, preserva a `message` da falha do provedor, o
  `code` opcional, o `http_status` e o `reset_at` fornecido pelo provedor. A
  mesma explicação aparece em `message`; o detalhe da sessão expõe
  `last_turn_diagnostic`. Os detalhes do diagnóstico persistem com o turno e o
  evento de conclusão dele.
- **O esgotamento da cota de uso não agenda uma nova tentativa.** Um limite de
  uso do Kimi reconhecido retorna `quota_limit` com o motivo de parada
  `QuotaLimit`. Quem chama decide quando enviar outro prompt. Um HTTP 403 ou um
  erro de autenticação sozinho não basta para classificar um limite de cota. O
  texto de renovação não é um prazo de nova tentativa inventado.
- **Uma nova tentativa do servidor mantém a espera esperando.** Quando o
  provedor recusa um turno e o Jev julga a falha transitória, o worker arma a
  própria nova tentativa desse turno e a envia; responder nesse momento faria o
  seu próximo prompt colidir com a nova tentativa. A espera responde quando a
  nova tentativa termina, com o resultado e o `turn_id` dela. Se o prazo passar
  antes, a resposta traz
  `"capacity_retry": { "attempt": 2, "retry_at_ms": 1788000000000 }`. Não envie
  um prompt enquanto esse campo estiver presente.
- `relay` descreve a visão ao vivo que o daemon tem desta sessão, quando um
  ator ativo a mantém:
  `{ "state": "unreachable", "detail": "ssh: connection refused" }`. `state` é
  `connected`, `disconnected` (conectando ou entre tentativas), `unreachable`,
  `target_missing` ou `projection_integrity`; `detail` é a descrição do
  problema feita pela própria visão. Ele está em todas as respostas de espera e
  nunca altera o resultado — é assim que um `timeout` distingue "o turno ainda
  está trabalhando" de "o daemon não consegue ver o worker". Uma sessão sem
  ator ativo não traz nenhum campo `relay`, em vez de uma leitura inventada.

### Ler a transcrição

```text
GET /api/v1/sessions/{session_id}/transcript?after_seq=0&limit=200
```

```json
{
  "session_id": "session-1",
  "latest_seq": 61,
  "execution": { "state": "idle" },
  "items": [
    {
      "stable_id": "item-12",
      "position": 43,
      "seq": 43,
      "role": "user",
      "text": "add a README line",
      "created_at_ms": 1788000000000,
      "last_changed_at_ms": 1788000000000,
      "body": { }
    }
  ]
}
```

Pagine por `seq`, não por `position`: uma mensagem do agente que ainda está em
streaming mantém a posição, mas recebe um novo `seq` cada vez que o conteúdo
dela cresce, portanto passar o maior `seq` que você viu como o próximo
`after_seq` devolve o item atualizado em vez de perdê-lo. Uma página cujo
último `seq` é igual a `latest_seq` está atualizada. `limit` tem o padrão 200 e
é limitado a 1000.

`role` é uma palavra estável — `user`, `agent`, `thought`, `tool`, `terminal`,
`plan`, `plan_proposal` ou `system` — e `text` é o item convertido em texto da
mesma forma que as outras interfaces o convertem. `body` é o item bruto
armazenado, moldado pelo harness e pelo tráfego ACP por trás dele. **`body` não
é estável**: leia-o quando precisar de uma estrutura que o texto não consegue
carregar e espere que o formato dele mude entre versões do Mjolnir.

A transcrição é lida da projeção durável, portanto responde da mesma forma
enquanto a sessão é executada e muito tempo depois que ela foi suspensa.

### Ler mensagens anteriores

`GET /api/v1/sessions/{session_id}/history` retorna até 128 itens armazenados
em ordem cronológica como `{ "items": [{ "role": "agent", "text": "..." }],
"before": { "position": 123, "stable_id": "agent:123" }, "frontier": 456 }`.
A primeira solicitação retorna a página mais recente. Para a página anterior,
passe `before_position` e `before_id`, os dois vindos de `before`. Um `before`
nulo significa o início da conversa. O cursor é exclusivo e usa a posição
original da mensagem, portanto novas mensagens e revisões de streaming não
deslocam as páginas.

O leitor **Mensagens anteriores** do navegador e o leitor **Ctrl+PgUp** do
terminal usam esse histórico durável. As visões ao vivo guardam os turnos
completos recentes; os pontos de controle continuam contendo a conversa
completa.

### Suspender, destruir ou interromper um turno

```text
POST /api/v1/sessions/{session_id}/suspend
POST /api/v1/sessions/{session_id}/destroy
POST /api/v1/sessions/{session_id}/interrupt-turn
```

Esses endpoints respondem `202` quando a solicitação é aceita. O destroy e o
interrupt-turn respondem sem conteúdo; o suspend responde com o corpo abaixo. A
aceitação não é a conclusão: inspecione o ciclo de vida e o erro da sessão, ou
use `mj wait` para a suspensão. Uma conversa ociosa por si só não diz nada
sobre a conclusão do ciclo de vida.

O suspend salva uma cópia de recuperação verificada antes de liberar o
ambiente. Quando essa cópia é verificada, ele para os subagentes do Mjolnir
ativos da sessão, sem uma cópia de recuperação própria para eles, e suspende
apenas a sessão. Uma suspensão que falha antes disso deixa os subagentes em
execução. Um subagente que ainda não entregou
o relatório perde o trabalho que não relatou. A resposta diz quantos
subagentes a suspensão para e avisa sobre esses:

```json
{
  "session_id": "0123abcd…",
  "stopped_subagents": 2,
  "subagents_not_handed_back": 1,
  "warning": "1 sub-agent has not handed back; suspending stops it"
}
```

`warning` é omitido quando todos os subagentes parados já tinham entregado o
relatório. O campo `acknowledge_active_subagents` que clientes mais antigos
enviam é aceito e ignorado. Para um clone independente cuja publicação não foi
verificada, informe `{"acknowledge_unpublished_work": true}` depois de revisar
o aviso. Uma suspensão que falhou informa o erro e preserva os recursos
recuperáveis; ela nunca passa silenciosamente para a destruição.

O destroy remove permanentemente o ambiente, o arquivo de recuperação e o
registro da sessão, incluindo os subagentes, depois de indexar as conversas
deles no índice de histórico.
Quando a destruição termina,
`GET /sessions/{id}` retorna `404`. A conversa indexada continua disponível
pelas rotas da API de histórico e por `mj sessions --session <id>`;
restaurá-la inicia uma nova sessão a partir do contexto da conversa, não a
partir do arquivo de recuperação excluído.

O interrupt-turn mantém o ambiente e a sessão disponíveis para outros prompts.
Para uma sessão que ainda está iniciando, ele retira os prompts guardados para
ela.
Não existe um endpoint `/close` nem um parâmetro `force`. A destruição está
disponível apenas pelo endpoint autenticado dedicado a ela, não pelas ações
genéricas do visualizador.

### Revisão antes do push

```text
POST /api/v1/sessions/{session_id}/review
GET  /api/v1/sessions/{session_id}/review
```

O `POST` inicia uma revisão do trabalho com commit da sessão. Ele responde
`202` assim que a revisão é aberta. As alterações rastreadas precisam ter
commit antes. Uma solicitação que não pode começar responde `409` com o motivo
em `error`.

O `GET` responde `200` com a revisão aberta, ou `"review": null` quando nenhuma
está aberta. Um veredito aparece quando está disponível. Uma sessão
desconhecida responde `404`.

### Revisão concluída

```text
GET /api/v1/sessions/{session_id}/reviews
GET /api/v1/sessions/{session_id}/reviews?review=<review_id>
```

A saída por revisor de uma revisão concluída, mantida depois que as sessões
dos revisores dela são destruídas. Sem `review`, responde a revisão concluída
mais recente; com ele, responde essa revisão. Um id de revisão desconhecido
responde `404`, e uma sessão desconhecida responde `404`.

`review` é null quando nenhuma revisão concluída está registrada. Caso
contrário, ele traz o id da revisão, a hora de término e a resolução dela
(`completed`, `failed` ou `cancelled`) e uma linha por papel de revisão. Cada
linha indica o papel, o rótulo dele, o id de comando dele, o id da sessão filha
do revisor, o perfil, o modelo e o esforço do revisor, o veredito do papel e o
turno do revisor com o uso de tokens dele. `handback` traz o texto a partir do
qual o resultado do papel foi decidido, portanto só está presente quando esse
revisor entregou o relatório e a revisão o usou; um papel com falha, pendente
ou cancelado não tem nenhum. A sessão filha pode não existir mais; o turno é
lido da contabilidade mantida.

### Retomar uma sessão suspensa

```text
POST /api/v1/sessions/{session_id}/resume
```

```json
{
  "profile_id": "codex",
  "target_id": "localhost",
  "workspace_id": "workspace-1",
  "queue": "start"
}
```

O corpo é opcional, assim como cada campo dele: o próprio registro da sessão
fornece o perfil, o destino e o espaço de trabalho com que ela foi executada
por último, portanto um POST sem corpo significa "continuar esta sessão de onde
ela parou". `queue` é `start` ou `discard` e decide o que acontece com os
prompts que estavam na fila quando a sessão foi suspensa; o padrão é `start`.

```json
{
  "session_id": "session-1",
  "workspace_id": "workspace-1",
  "profile_id": "codex",
  "target_id": "localhost"
}
```

A resposta é `202` com as configurações que a retomada vai realmente usar.
Como na criação, ela responde antes que a sessão esteja ativa: restaurar um
ponto de controle em um destino novo leva minutos. Espere a sessão sem um
`turn_id`, e a espera bloqueia enquanto a retomada é executada e retorna
quando a sessão está ativa; uma retomada que falha responde `stopped` com o
motivo.

Esta é a mesma operação que o assistente Retomar do terminal executa, com a
mesma verificação prévia do repositório e o mesmo resumo de transição entre
harness. Uma sessão em execução é recusada com `409` — suspenda-a primeiro, ou
use um move para mudar onde uma sessão ativa é executada. Uma sessão sem ponto
de controle para restaurar, como uma cuja inicialização falhou antes do
primeiro ponto de controle, também é recusada com `409`; remova-a com
`mj destroy`. O modelo e o esforço não fazem parte desta solicitação:
aplique-os com `PATCH /sessions/{id}/config` quando a espera retornar.

### Extrair o trabalho

```text
GET  /api/v1/sessions/{session_id}/diff
GET  /api/v1/sessions/{session_id}/files?path=src/main.rs
POST /api/v1/sessions/{session_id}/export
```

O `diff` responde `text/x-diff` com um diffstat das alterações rastreadas em
relação à base de inicialização da sessão e uma lista separada dos arquivos não
rastreados. Adicione um ou mais parâmetros de consulta `path` para receber um
patch unificado desses caminhos rastreados, incluindo as alterações com commit,
preparadas e não preparadas. Por exemplo,
`GET /api/v1/sessions/{session_id}/diff?path=src/main.rs&path=README.md`.
Os caminhos são literais e relativos à raiz da cópia de trabalho. Os caminhos
não rastreados são recusados com `409`. Use `mj fetch` para lê-los.

Adicione `base=<revision>` para escolher um commit de comparação explícito sem
alterar a linha de base de inicialização registrada. Revisões Git como
`HEAD~2` são aceitas. Revisões desconhecidas retornam `409`. Adicione
`json=true` para receber `application/json` com `diff`, `base`, `head` e
`head_descends_from_base`. Um resumo também inclui `tracked_files` com os
caminhos e as contagens de linhas (ou um marcador de binário),
`untracked_files` com até 500 caminhos ordenados e `untracked_total` com a
contagem total. As listas de arquivos vazias podem ser omitidas.

`base` e `head` são IDs de commit resolvidos. `head_descends_from_base` é
`false` depois de um rebase, de um amend ou de um reset que deixa a base fora
do histórico do HEAD, portanto a comparação pode incluir alterações de
histórico além do trabalho da sessão. Workers mais antigos podem omitir campos
ou exigir um upgrade para essas opções.

O `files` lê um arquivo ou um diretório no destino da sessão. Um arquivo
responde `application/octet-stream` com os bytes dele; um diretório responde
`application/zip` com um arquivo compactado de tudo o que há abaixo dele, em
que os links simbólicos são armazenados como links em vez de seguidos. Com
`list=true`, ele responde `application/json`: `{ "path", "entries": [...] }`,
em que cada entrada tem `name`, `kind` (`file`, `directory`, `symlink` ou
`other`), `size` em bytes, `modified` como RFC 3339 em UTC ou `null`, e
`target` para um link simbólico. Um diretório lista as entradas dele em ordem
de nome; um arquivo lista a si mesmo. Em qualquer caso, o cabeçalho
`x-mj-fetched-path` indica onde o caminho foi resolvido no destino, codificado
como form-urlencoded porque um caminho não precisa ser texto de cabeçalho
válido.

Um caminho relativo é resolvido no diretório em que o agente da sessão é
executado — o diretório do repositório principal, qualquer que seja o tipo de
destino —, portanto um caminho que o agente usaria significa a mesma coisa
aqui. Um `..` alcança um repositório irmão de um bundle com vários
repositórios, como em `../other/src/main.rs`, e para na raiz do espaço de
trabalho que esses repositórios compartilham. Uma sessão com um único
repositório não tem irmão para alcançar, portanto nela o `..` para no próprio
diretório do agente. Um caminho absoluto é lido como o destino o escreve, para
que uma sessão possa ler as evidências que outra sessão cita, como o relatório
de um subagente ou uma sondagem em `/tmp`.

Depois que os links simbólicos são resolvidos, o caminho precisa estar dentro
desse limite, no diretório que contém os diretórios de relatórios dos
subagentes da sessão ou no diretório temporário do destino. Um caminho vazio é
`400`. Um caminho fora desses diretórios é `409`, assim como um caminho que não
existe e um worker instalado antes que os diretórios pudessem ser buscados;
retomar a sessão faz o upgrade do worker. Os arquivos, os arquivos compactados
de diretórios e as listagens não têm limite de tamanho para o fetch. As
respostas de arquivo e de arquivo compactado são transmitidas com um tamanho de
conteúdo; o encerramento do daemon termina uma transmissão ativa. Os clientes
podem tentar esta leitura novamente depois de se reconectarem ao daemon
substituto. A CLI e a ferramenta de fetch do MCP tentam novamente as
transferências interrompidas de forma automática depois da substituição do
daemon.

O `export` recebe a forma que você quer:

```json
{ "kind": "patch" }
{ "kind": "branch", "branch": "review/one" }
{ "kind": "bundle" }
```

- `patch` responde um patch unificado de todas as alterações rastreadas como
  `text/x-diff`. Use `mj fetch` para ler os arquivos não rastreados.
- `branch` faz push do HEAD atual da sessão para o remoto de push do
  repositório (`remote.pushDefault` ou, caso contrário, `origin`) e responde
  `{ "branch": "review/one", "remote": "origin" }`.
- `bundle` responde `application/octet-stream` com um cabeçalho
  `Content-Disposition: attachment; filename="<session>-<repo>.bundle"`.
  Os bytes são um bundle git que o `git bundle verify` aceita.

Pré-condições, todas respondendo `409` com o motivo:

| Exportação | Precisa de |
| --- | --- |
| `diff`, `files`, `branch` | Um destino ativo. Uma sessão suspensa não tem nenhum; use o bundle. |
| `branch` | Uma sessão ociosa — um push no meio de um turno publicaria uma árvore que o agente ainda está alterando —, um nome de branch válido e um remoto de push configurado. |
| `diff` | Um commit de base registrado, ou uma branch de sessão cujo reflog ainda indica onde ela começou. |
| `bundle` | Commits além da base da sessão. Uma sessão ativa tem o ponto de controle salvo primeiro; uma suspensa é lida do último ponto de controle, portanto esta exportação também funciona depois que o destino deixou de existir. |

### Alterar o que o dashboard mostra

```text
POST /api/v1/ui/requests
{"from_session_id": "3f2a…", "action": {"kind": "stage_settings",
  "edits": [{"path": ["notify", "bell"], "value": false}]}}
```

```json
{"id": 4, "dashboards": 1}
```

Todos os dashboards no terminal conectados aplicam a solicitação como se a
pessoa tivesse pressionado as teclas. `action.kind` é um destes:

- `pane_size`, com `pane` (`sessions`, `targets` ou `profiles`) e `size`
  (`minimized`, `standard` ou `maximized`).
- `show_session`, com `session_id` e `placement` (`main`, `right` ou
  `below`).
- `stage_settings`, com `edits`, uma lista de caminhos e valores de
  Configurações.

As configurações preparadas abrem Configurações com as alterações preenchidas,
mas não salvas; somente o Salvar da pessoa as grava, portanto esta rota nunca
altera a configuração. `from_session_id` é opcional e indica a sessão cujo
agente fez o pedido, para o aviso do dashboard. O daemon verifica a
solicitação inteira antes de publicá-la: uma sessão, uma configuração ou um
valor desconhecido retorna **400** com o motivo, e nada é mostrado. Sem nenhum
dashboard conectado, ela retorna **409**. `dashboards` conta os dashboards que
estavam conectados para receber a solicitação. O visualizador web não age
sobre essas solicitações.

## Equivalentes na CLI

| Comando | Rota |
| --- | --- |
| `mj api-info` | — (exibe o URL base) |
| `mj workspaces list` | `GET /workspaces` |
| `mj workspaces create <name>` | `POST /workspaces` |
| `mj sessions` | `GET /sessions` |
| `mj sessions --session <id>` | `GET /sessions/{id}` |
| `mj new` | `POST /sessions` |
| `mj prompt --session <id> <text>` | `POST /sessions/{id}/prompt` e, depois, `POST /sessions/{id}/wait` no turno que ela retornou |
| `mj message --session <id> <text>` | `POST /sessions/{id}/message` (a partir do seu próprio shell, sem `sender_session_id`) |
| `mj wait --session <id>` | `POST /sessions/{id}/wait` |
| `mj transcript --session <id>` | `GET /sessions/{id}/transcript` |
| `mj diff --session <id> [<path>...]` | `GET /sessions/{id}/diff`, com um parâmetro de consulta `path` por arquivo selecionado |
| `mj export --session <id> --kind patch\|branch\|bundle` | `POST /sessions/{id}/export` |
| `mj fetch --session <id> --path <path> [--ls]` | `GET /sessions/{id}/files?path=[&list=true]` |
| `mj suspend --session <id>` | `POST /sessions/{id}/suspend` |
| `mj resume --session <id>` | `POST /sessions/{id}/resume` |
| `mj destroy --session <id>` | `POST /sessions/{id}/destroy` |
| `mj interrupt-turn --session <id>` | `POST /sessions/{id}/interrupt-turn` |
| `mj review start --session <id>` | `POST /sessions/{id}/review` |
| `mj review status --session <id>` | `GET /sessions/{id}/review` |
| `mj review show --session <id> [--review <id>]` | `GET /sessions/{id}/reviews[?review=<id>]` |
| `mj stop-task --session <id> <task-id>` | `POST /sessions/{id}/background-tasks/stop` |
| `mj ui pane\|show\|settings …` | `POST /ui/requests` |

Estes comandos aceitam `--json`. O `mj stop-task` exibe o relatório agregado
dos IDs de tarefas aceitas, ignoradas e com falha; os outros comandos exibem a
resposta da rota sem alterações.

## Uma execução completa

```console
mj workspaces create scripts
mj new --workspace scripts --profile codex --target localhost --project-directory . \
  "add a README line"
mj wait --session <id>
mj prompt --session <id> "now add a test"
mj diff --session <id>
mj export --session <id> --kind bundle --out work.bundle
mj suspend --session <id> --acknowledge-unpublished-work
```

`mj transcript --session <id>` continua respondendo depois da suspensão: a
projeção e o registro da sessão são mantidos. Consulte [ciclo de vida das
sessões](/pt-br/sessions/) para saber o que suspender e
retomar fazem, e [limites de segurança](/pt-br/security/) para saber o que o
token alcança.


## Descobrir e alterar as configurações do modelo

`GET /api/v1/profiles/{profile_id}/config` retorna `model`, `models`, `efforts`
e `observed_at` (segundos Unix). Cada opção contém o `value` exato, o `name` de
exibição e uma `description` opcional. Adicione `?model=<value>` para descobrir
as opções de esforço desse modelo. A lista contém apenas o que a lista de
permissões `models` do perfil deixa passar (o modelo atual dele é sempre
listado); adicione `?unrestricted=true` para tudo o que o harness anuncia. Um cache vazio é preenchido automaticamente com uma
sondagem do harness sem prompt; nenhuma sessão de projeto nem nenhum contêiner
é criado. A primeira consulta pode instalar o harness gerenciado no controlador
e levar vários minutos. Atualmente, a descoberta exige um controlador Unix com
os pré-requisitos de instalação do harness e acesso ao provedor do perfil.

O cache persiste entre reinicializações do daemon, expira depois de 24 horas e
é indexado pelas configurações do perfil e pela versão da instalação do
harness. Os esforços ficam em cache por modelo. As consultas simultâneas sem
cache compartilham a descoberta. As falhas de sondagem continuam podendo ser
tentadas novamente e retornam `503` com a causa delas. Os workers gerenciados
ativos com uma build correspondente atualizam as entradas específicas de cada
modelo. Os harness em contêiner continuam sendo a referência sobre as
configurações que realmente aceitam.

O `POST /sessions` descobre e valida automaticamente o `model` e o `effort`
pedidos antes de montar o bundle ou de provisionar. Um seletor desconhecido
retorna `400` com os valores disponíveis, depois de atualizar as opções em
cache. Com um `profile_id` omitido, o daemon usa o perfil padrão salvo como
âncora de elegibilidade e classifica os perfis que oferecem a seleção pedida
pela folga de cota ajustada aos horários de renovação das janelas, com os
perfis com cobrança por uso (chave de API) depois de todos os perfis de
assinatura que têm ou podem ter cota restante. As configurações são aplicadas
primeiro o modelo e depois o esforço, usando as opções atualizadas do modelo.
Uma falha posterior de configuração no destino deixa a sessão disponível para
reparo e é informada pelo `wait`. Ela não consome um turno de prompt.

As respostas de sessão incluem `config_options`, com a `key`, o `label`, o
`current` e as `choices` de cada configuração. Aplique uma configuração com:

```http
PATCH /api/v1/sessions/{session_id}/config
Content-Type: application/json

{"key":"model","value":"kimi-code/k3"}
```

A rota espera que a configuração seja aplicada e retorna a sessão atualizada.
As opções anunciadas inválidas retornam `400`; um comando de configuração
rejeitado retorna `409` com o motivo. A inicialização precisa terminar antes
que os chamadores alterem as configurações ou enviem outro prompt. Depois de
reparar uma inicialização com falha, envie um novo prompt explicitamente; o
primeiro prompt original não é repetido.

```sh
mj models --profile kimi --json
mj models --profile kimi --model kimi-code/k3 --json
mj set-config --session "$id" --key model --value kimi-code/k3 --json
mj set-config --session "$id" --key effort --value high --json
```

## Seleção de espaço de trabalho e interrupção do provisionamento

`GET /api/v1/sessions?workspace_id=<id>` filtra a lista de sessões. A CLI
resolve `mj sessions --workspace <name>` para o ID desse espaço de trabalho.
Sem um seletor, a lista inclui todos os espaços de trabalho.

O `POST /api/v1/sessions` aceita `workspace_id`. Quando a solicitação não
indica nenhum, ela usa o único espaço de trabalho da instância quando há
exatamente um. Uma instância sem nenhum espaço de trabalho responde `409` e diz
como criar um, e uma instância com vários precisa de um `workspace_id`
explícito. Nenhuma sessão é colocada em um espaço de trabalho que o dashboard e
o visualizador não listam. O `mj new` da CLI sempre indica o espaço de trabalho
dele. `GET /api/v1/workspaces` e `POST /api/v1/workspaces` são as rotas para
escolher de forma deliberada.

A suspensão (`POST /api/v1/sessions/{session_id}/suspend`) é aceita enquanto o
provisionamento ou outra operação de ciclo de vida está em andamento. Ela
cancela o trabalho que pode ser cancelado, impede o prompt inicial, espera que
a operação antiga libere a posse e depois faz a limpeza. As suspensões
repetidas se juntam à mesma operação. O `wait` de uma sessão em suspensão
retorna `stopped`, inclusive quando uma inicialização anterior falhou. Os erros
de limpeza continuam visíveis no estado da sessão. Uma suspensão cuja
reinicialização do worker falha deixa a sessão em `error`, com a
falha registrada no estado dela. Tente a suspensão novamente depois de resolver o erro. Use `mj destroy` somente quando quiser descartar o ambiente e a cópia de recuperação.

A CLI e o `mj api-info` sondam o suporte à API e obtêm as credenciais pelo controle autenticado. Um
daemon anterior a esta API produz uma instrução explícita de
`mj daemon restart`; nenhuma reinicialização é feita automaticamente.
Visualizadores desativados, falhas de conexão, versões de API incompatíveis e
tokens ausentes têm diagnósticos separados.


## Uso e transcrições filtradas

`GET /api/v1/sessions/{id}/usage?after_seq=0&limit=200` retorna os `turns`
registrados, `next_after_seq`, `latest_seq`, `totals` e `coverage`. Retome com
`next_after_seq`. Cada turno inclui a identidade do comando, a sequência de
conclusão, o resultado e um `usage` opcional. As respostas de espera também
incluem o uso desse turno quando informado. Os registros persistem depois da
suspensão e da reinicialização do daemon. O histórico começa com os eventos
projetados por esta versão; o uso mais antigo não é preenchido
retroativamente.

O escopo do uso é `turn`, `last_request` ou `unspecified`. O adaptador gerenciado
do Claude informa o turno inteiro. O adaptador gerenciado do Codex 1.11.2
informa o consumo de todas as solicitações ao modelo de um prompt, incluindo o
cancelamento. Linhas de base desconhecidas na retomada, relatórios ausentes ou
reinicializações de contadores mantêm a cobertura incompleta (`unspecified`).
Os adaptadores mais antigos do Codex e os relatórios históricos mantêm o escopo
`last_request`. Os metadados nativos do registro de prompts do Grok e as
notificações de conclusão correspondentes informam o consumo do turno inteiro;
os relatórios explicitamente incompletos mantêm o escopo `unspecified`. Os
relatórios do Kimi mantêm o escopo `unspecified`. O adaptador gerenciado do
Muse 0.4.3 e posteriores informam o uso do turno inteiro na resposta ao prompt
e omitem o relatório quando o backend não informou nenhuma etapa de modelo; os
adaptadores mais antigos do Muse não produzem relatórios de tokens.
Somente os relatórios conhecidos de turno inteiro contribuem para `totals`.
Cada contador inclui `tokens` e `reported_turns`; `coverage` conta os turnos
registrados, os relatórios completos, os relatórios parciais de última
solicitação, os relatórios não especificados e os relatórios ausentes. Um
contador ausente continua ausente. Estes são totais informados para os turnos
cobertos, não uma estimativa de cobrança.
O uso do Grok e do Muse também pode trazer `provider_details`: `model_calls`,
`api_duration_ms`, o `elapsed_ms` do provedor, `cost` e um mapa `model_usage`
opcionais, indexado pelos IDs de modelo exatos do provedor (por exemplo,
`grok-4.6-build`). O Muse informa `model_calls`, `api_duration_ms` e
`model_usage`, e nenhum custo: o plano do Muse é medido por assinatura,
portanto um turno não traz preço. Cada linha de modelo usa os mesmos campos de
tokens normalizados. A entrada completa já inclui as leituras de cache e a
criação de cache; a saída já inclui o raciocínio. Não adicione esses
subconjuntos de novo à entrada/saída, nem adicione as linhas de modelo ao total
de nível superior do turno.

O `cost` do turno traz o `usd_ticks` inteiro exato (10¹⁰ ticks por USD), a
**string** decimal exata `usd` e `is_partial`. Um custo parcial é um subtotal
informado, não uma cobrança completa. Um custo ausente significa desconhecido,
não gratuito. O tempo decorrido do provedor é separado do `elapsed_ms` de nível
superior da espera do Mjolnir. Os relatórios duplicados de resposta e de
notificação são conciliados pela identidade nativa do prompt, não somados.
Esses detalhes são coletados para os turnos futuros; o uso histórico ausente
continua ausente. Faça o upgrade do controlador antes dos workers: os novos
workers exigem leitores do protocolo de relay 13 para preservar os detalhes do provedor ao verificar os hashes dos eventos. Os novos controladores ainda conseguem ler workers e
registros mais antigos.

`provider_session_cost`, quando presente, é o valor cumulativo da sessão mais
recente informado pelo provedor, com a moeda e o horário da observação. Ele não
é somado entre reinicializações da sessão do provedor. A ocupação da janela de
contexto não é o mesmo que tokens consumidos.

`GET /api/v1/sessions/{id}/transcript?role=agent&role=user&after_seq=0&limit=200`
filtra os papéis selecionados antes de aplicar o limite. Envie `role` uma vez
para um papel, ou repita-o para selecionar vários. Os papéis são `user`,
`agent`, `thought`, `tool`, `terminal`, `plan`, `plan_proposal` e `system`.
Omita `role` para todos os itens; esse padrão da API não mudou. Use
`next_after_seq` para retomar, inclusive em páginas filtradas vazias. Quando
não restam mais itens correspondentes, o cursor avança pelos papéis excluídos
até `latest_seq`. O limite pedido é flexível quando vários itens compartilham
uma sequência de evento: todos os itens empatados vão juntos, para que a
paginação não possa pulá-los. As atualizações de streaming continuam sendo
retornadas quando a sequência delas avança.

Adicione `finished_only=true` para pedir apenas os itens do agente cujo
`body.streaming` é `false`; essa opção não altera a resposta padrão. Ela
implica `role=agent`, portanto omitir `role` ou informar apenas `role=agent`
funciona, enquanto incluir qualquer outro papel retorna `400 Bad Request`.
Neste modo, `next_after_seq` é um cursor de retomada exclusivo para o prefixo
terminado: ele nunca ultrapassa a sequência do item do agente aberto mais
antigo no momento. Quando o limite da página é atingido antes dessa barreira, o
cursor é a última sequência retornada; caso contrário, ele avança pelas linhas
filtradas que não são do agente até logo antes da barreira, ou até
`latest_seq` quando nenhum item do agente está aberto. Passe exatamente esse
cursor na próxima consulta; o item aberto continua elegível e é retornado
quando o fluxo dele é fechado. `latest_seq` continua sendo a sequência mais
recente entre todos os papéis e não é um cursor de retomada neste modo.

Fechado significa que `body.streaming` era `false` na leitura da projeção. O
ACP ainda pode acrescentar blocos tardios ao mesmo `stable_id` depois disso,
avançando a sequência desse item. Um consumidor que elimina duplicatas apenas
por `stable_id` pode ignorar essa revisão tardia; a consulta finished-only não
promete a entrega dos blocos posteriores ao fechamento.

```sh
mj usage --session SESSION --json
mj transcript --session SESSION --role agent --limit 20 --json
```


## Acompanhar eventos e a atividade atual

`GET /api/v1/events` transmite server-sent events usando a mesma autenticação
e os mesmos cabeçalhos de versão das outras rotas v1. Os filtros opcionais
`session_id` e `workspace_id` se aplicam em conjunto. O filtro por espaço de
trabalho usa o espaço de trabalho atual da sessão.

Sem um cursor, o fluxo acompanha os novos eventos duráveis a partir da
fronteira atual do banco de dados. Use `after_seq=0` para repetir todo o
histórico durável mantido, ou retome depois da última sequência entregue com
`after_seq=N` ou com o cabeçalho `Last-Event-ID: N`. Cursores conflitantes,
valores negativos ou fora do intervalo e cursores à frente deste banco de dados
retornam 400. Os IDs de sequência são globais; lacunas em um fluxo filtrado são
normais.

Cada quadro SSE durável tem um `id` igual à sequência dele e um `event`
correspondente ao `type` do JSON. Por exemplo:

```text
id: 42
event: input_resolved
data: {"seq":42,"session_id":"SESSION","recorded_at_ms":1789200000000,"type":"input_resolved","data":{"elicitation_id":"REQUEST","turn_id":12,"action":"accept"}}

```

| Evento | `data` |
| --- | --- |
| `turn_started` | `turn`: ID de comando do prompt, `accepted_ordinal` (o ID de turno da API, quando conhecido), posição inicial na transcrição e horário de início. |
| `turn_ended` | `turn`: identidade do comando e do turno, ordinal e horário de conclusão, resultado e uso informado opcional. |
| `command_ended` | Identidade do comando, dono, tipo, resultado estruturado e causa e correlação opcionais. |
| `session_fault` | `reason` tipado, `message` e `command_id` anulável para uma falha no nível da sessão. |
| `legacy_notice` | `original_type`, `message` e `command_id` anulável para diagnósticos históricos não classificados. |
| `input_required` | `turn_id` anulável; `request` contém a elicitação ACP normalizada e o esquema de resposta para a entrada estruturada. Ele está ausente quando o Jev encerra um turno com `awaiting_input`. |
| `input_resolved` | `elicitation_id`, `turn_id` anulável e `action`; `cleared` significa que a solicitação desapareceu sem que uma resposta explícita fosse observada. |
| `activity_changed` | Estado atual transitório: `activity` contém o `state` da interface, `details` anulável, `is_idle`, `waiting_for_input` e `capacity_retry`. Esses quadros não têm `id` SSE. |

Os eventos terminais descrevem o objeto que terminou. Um `turn_ended` com falha
é o sinal de que um prompt aceito falhou. Um `command_ended` com falha descreve
a operação de controle ou de shell dele; ele não estabelece que um turno do
agente falhou. `session_fault` registra um problema no nível da sessão, não uma
alteração retroativa em turnos concluídos. Esses eventos não prescrevem novas
tentativas nem pausas automáticas.

`turn.outcome.kind` é `completed`, `input_required`, `cancelled`, `rejected`,
`interrupted` ou `failed`. Os resultados sem sucesso incluem `reason` e
`message`; `stop_reason` preserva o valor original do harness. Os diagnósticos
do provedor e o uso continuam em `turn`. O esgotamento da cota é `failed` com o
motivo `quota_limit`. Uma recusa
informada pelo harness, como um filtro de conteúdo do provedor, é `failed` com
o motivo `provider_failure`.
Os finais de harness desconhecidos são `failed` com o motivo
`unrecognized_stop_reason`. Os eventos, o `mj wait` e a renderização da
transcrição compartilham essa classificação; o `wait` mantém os próprios
códigos de saída.

`command_ended` inclui `owner` (`worker` ou `daemon`), `command_id`,
`command_kind` e `outcome` (`succeeded`, `cancelled`, `rejected` ou `failed`).
Os resultados sem sucesso incluem `reason` e `message`. Um comando de
cancelamento bem-sucedido tem o resultado `succeeded`; o alvo dele tem o
resultado `cancelled`. Os resultados de ponto de controle do daemon podem
incluir `related_command_ids` para as barreiras de worker deles. Um ponto de
controle só tem sucesso depois que o arquivo verificado e os metadados dele se
tornam duráveis. A liberação da barreira sozinha não comprova o sucesso do
ponto de controle.

Por exemplo, a desconexão do controlador libera uma barreira de ponto de
controle do worker:

```json
{"type":"command_ended","data":{"owner":"worker","command_id":"opaque-id","command_kind":"begin_checkpoint","outcome":"cancelled","reason":"controller_disconnected","message":"Checkpoint barrier cancelled because its controller disconnected"}}
```

Outros motivos incluem `owner_lost_on_restart`, `requested_cancellation`,
`admission_rejected`, `command_failed`, `worker_restarted`, `runtime_stopped`,
`runtime_failure`, `nonzero_exit`, `signaled`, `timed_out`, `startup_failed`,
`lifecycle_failed`, `runtime_unavailable`, `checkpoint_failed`,
`checkpoint_deferred`, `controller_restarted` e `provider_failure`.
Os motivos são fatos estruturados; o texto dos diagnósticos e os prefixos dos
IDs de comando não são contratos de classificação.

Este contrato substitui os novos eventos `error` genéricos. O upgrade preserva
os números de sequência e os horários históricos, normaliza os resultados de
turno mantidos e expõe os antigos erros genéricos como `legacy_notice` com
`original_type: "error"`. Ele não tenta adivinhar o domínio deles a partir das
mensagens ou dos IDs. Os workers mais antigos sem causas terminais tipadas
também podem produzir avisos legados até o upgrade normal deles quando
ociosos. As causas de turno históricas ausentes são `legacy_unclassified`,
nunca presumidas inofensivas. As novas variantes de evento armazenadas exigem
uma migração do banco de dados para a frente; executáveis mais antigos
incompatíveis não conseguem acessar esse armazenamento após o upgrade.

Os inícios de prompt, as conclusões e as transições explícitas de entrada são
registrados no diário junto com a transação de projeção do relay deles,
incluindo as transições intermediárias dentro de um mesmo lote de projeção. A
atividade é entregue a partir do snapshot atual da interface depois da
recuperação durável, em todas as conexões e sempre que muda. Atividades
intermediárias breves podem ser agrupadas. Os quadros de atividade não têm `id`
SSE; o `seq` JSON deles é a posição durável alcançada por este fluxo, não um ID
único de evento de atividade. Várias atualizações de atividade podem
compartilhar essa posição. Não elimine duplicatas de atividade por `seq`.
Somente a atividade mais recente de cada sessão é armazenada, sem acrescentar
histórico de atividade. As linhas históricas de `activity_changed` são omitidas
da repetição e removidas em lotes limitados em segundo plano. A limpeza
preserva os eventos de ciclo de vida e as fronteiras de sequência; as páginas
liberadas podem ser reutilizadas pelo SQLite sem compactar o arquivo do banco
de dados. O `details.kind` da atividade é `turn`, `step`, `background`, `idle`
ou `lifecycle`, com os horários de início/ociosidade disponíveis e um rótulo.
Uma atividade desconhecida não tem detalhes. Ocioso usa a classificação
existente da interface: nenhum trabalho em primeiro plano nem em segundo plano.
O silêncio decorrido não produz um estado de travamento separado. A entrada
pendente e as novas tentativas de capacidade continuam sendo fatos separados.

Enquanto um turno ou uma chamada de ferramenta está em andamento,
`details.last_activity_at_ms` informa quando algo chegou do harness pela última
vez. Subtraia-o da hora atual para obter a idade do silêncio. O Mjolnir
publica isso e não age a partir disso: um turno que espera uma compilação longa
fica em silêncio e saudável, e encerrar um turno com base em um palpite destrói
trabalho real. O `mj wait` inclui a idade do silêncio na mensagem de `timeout`
dele, e o `mj sessions --session` a exibe, para que um orquestrador possa
decidir se continua esperando ou se chama `mj interrupt-turn`. O campo está
ausente para uma sessão ociosa, para uma sessão que o daemon não consegue ver
no momento e em workers antigos demais para informar o relógio do ACP.

O histórico durável sobrevive à parada da sessão e à reinicialização do daemon
e é excluído quando a sessão dele é esquecida. O registro começa com esta
versão; as transições antigas não são preenchidas retroativamente. Os
consumidores devem salvar o último ID processado e eliminar os IDs repetidos
depois de se reconectarem. A atividade, por sua vez, é ressincronizada a partir
do snapshot atual na reconexão e não promete a repetição dos estados
intermediários. Os leitores lentos são colocados em buffer dentro de limites
fixos e não conseguem bloquear a execução da sessão. Os comentários de
keepalive não trazem nenhum evento de aplicação. Uma falha
de armazenamento pode enviar um quadro `stream_error` sem número e encerrar o
fluxo; reconecte-se a partir do último ID processado. O visualizador web assina as atualizações de snapshot em `/api/v1/viewer/events`.

```sh
mj events --session SESSION --after-seq 0
mj events --workspace-id WORKSPACE_ID --after-seq 42
mj --workspace WORKSPACE_NAME events
```

O `mj events` exibe um evento JSON por linha. Omita o cursor para acompanhar
apenas os eventos novos; pressione Ctrl-C para parar. Depois de uma conexão
interrompida, reinicie com o último `seq` exibido como `--after-seq`.

## Enviar arquivos e responder a perguntas estruturadas

`PUT /api/v1/sessions/{id}/files?path=input.json` aceita um corpo binário bruto
de até 16 MiB e retorna `{ "path": "input.json", "bytes": 123 }`.
O caminho é relativo ao diretório do agente, como nas leituras de arquivos,
portanto um envio vai parar onde uma leitura do mesmo caminho o encontra, e um
`..` para no mesmo limite. Os diretórios pai são criados. Os caminhos
absolutos, os caminhos além do limite e os caminhos com links simbólicos são
recusados. Os arquivos existentes exigem `overwrite=true`; a publicação é
atômica.
O worker verifica a contagem de bytes esperada antes da publicação, portanto as
transferências interrompidas não conseguem publicar arquivos truncados.

A sessão precisa ter um worker ativo e ocioso, sem inicialização, trabalho na
fila nem trabalho em segundo plano ativo. O controlador mantém uma barreira no
worker durante a transferência e depois a libera sem salvar um ponto de
controle. As transferências têm um prazo de cinco minutos. Cancelar a
solicitação sinaliza ao subprocesso que pare; a transferência supervisionada
mantém a posse até que o subprocesso termine. Um arquivo completo publicado
antes do cancelamento permanece no lugar. Um worker instalado mais antigo
precisa receber um upgrade, por meio da retomada da sessão, antes que este
comando fique disponível.

`GET /api/v1/sessions/{id}/elicitations` lista as solicitações de entrada
estruturada pendentes. Elas também aparecem como `pending_elicitations` no
detalhe da sessão. Responda com
`POST /api/v1/sessions/{id}/elicitations/{request_id}` e um destes:

```json
{"action":"accept","content":{"name":"example"}}
```

```json
{"action":"decline"}
```

```json
{"action":"cancel"}
```

As respostas em texto livre usam um formulário ACP com um campo de texto, como
o campo `name` acima. As perguntas de escolha e as aprovações de plano usam o
esquema fornecido pelo harness; inspecione a solicitação pendente antes de
montar a resposta. Essas solicitações explícitas emitem `input_required`, e a
resolução delas emite `input_resolved` no fluxo de eventos. Uma pergunta do
assistente escrita apenas no texto do chat não é uma elicitação ACP. Quando o
Jev identifica com confiança uma pergunta assim durante um turno inativo, um
evento `input_required` sem `request` precede o `turn_ended`; responda com um
novo prompt em vez de usar o endpoint de resposta a elicitações.

A resposta é verificada em relação à solicitação real, incluindo os campos
obrigatórios e as opções permitidas, antes do envio. Um envio bem-sucedido
retorna 202; uma solicitação desconhecida retorna 404, e uma resposta inválida
retorna 400.

Adicione `"return_on_input": true` a uma solicitação de espera para retornar
`input_required` com `pending_elicitations` quando uma resposta estruturada for
necessária. Isso não significa que o turno terminou. Envie a resposta e depois
espere novamente. As esperas comuns mantêm o comportamento existente para as
solicitações estruturadas. Um turno concluído com `awaiting_input` retorna
`input_required` mesmo sem `return_on_input`; o `pending_elicitations` dele
pode estar vazio.

```sh
mj put-file --session SESSION --path project/input.json ./input.json
mj put-file --session SESSION --path project/input.json --overwrite ./input.json
mj wait --session SESSION --return-on-input --json
mj elicitations --session SESSION --json
mj respond --session SESSION --elicitation REQUEST --response-file answer.json
```

O `mj put-file` aceita `-` como origem para um stdin binário. O `mj respond`
aceita uma resposta JSON posicional ou `-` para o stdin. O `mj prompt` também
aceita `--return-on-input`. A CLI termina com sucesso nos resultados
`input_required` para que um orquestrador possa responder e voltar a esperar.

### Upgrades de contêiner

`GET /api/v1/sessions/{id}/container-upgrade` retorna a imagem atual
inspecionada, a imagem de destino selecionada, as identidades imutáveis quando
estão em cache, os caminhos de montagem mantidos e o aviso sobre a camada
gravável. Os layouts de preservação não compatíveis retornam um erro sem parar
o worker.

`POST /api/v1/sessions/{id}/container-upgrade` aceita
`{"selection": <the preview>, "acknowledge_writable_layer_loss": true}`. O
daemon verifica a seleção novamente, persiste a solicitação e retorna 202. Um
worker ocupado termina o trabalho aceito antes da substituição; as solicitações
em espera sobrevivem à substituição do daemon. Um `DELETE` no mesmo caminho
cancela uma solicitação pendente antes que a substituição comece. O status de
ciclo de vida existente informa o progresso e o cancelamento.

`POST /api/v1/sessions/{id}/restart` faz uma reinicialização normal do agente
dentro do contêiner existente, preservando o sistema de arquivos dele. A
substituição do contêiner exige a operação de upgrade separada e a confirmação
dela.


## Rotas adicionais de agente e de cliente

Todos os caminhos abaixo são relativos a `/api/v1`. Estas rotas aceitam a autenticação da API descrita acima, exceto `/prove`, que não é autenticada. Um cookie de visualizador autenticado também é aceito pelo roteador bearer.

| Método e caminho | Solicitação e resposta |
| --- | --- |
| `GET /usage/report` | Parâmetros de consulta opcionais `profile`, `hour_start_ms`, `hour_starts_ms` separados por vírgula e `include_suspended`; retorna o relatório de uso das sessões. `hour_starts_ms` substitui `hour_start_ms`. Consulte [uso e cota](/pt-br/usage-and-quota/). |
| `GET /sessions/{id}/usage/tree` | Retorna a árvore de uso da sessão, ou 404 quando não existe nenhuma identidade de contabilização. |
| `GET /sessions/{id}/notices` | Retorna um array dos avisos de execução mantidos, incluindo os avisos de limpeza depois da destruição. |
| `POST /sessions/{id}/events` | O JSON `{"key":"producer-key","text":"event text","wake":false}` coloca na fila um evento durável; retorna 202 com `key` e `inserted`. A chave torna as novas tentativas idempotentes. Consulte [GitHub Watch](/pt-br/github-watch/). |
| `GET /sessions/{id}/subagents` | Retorna `{"subagents":[...]}`, excluindo os revisores. |
| `POST /sessions/{id}/turn-control` | Envia como JSON um comando de controle de relay compatível publicado pelo worker; os comandos não compatíveis retornam 400. |
| `GET /sessions/{id}/suspend-preflight` | Consultas booleanas opcionais `dry_run`, `without_checkpoint` e `history_only`; retorna a verificação prévia da suspensão e os bloqueios. |
| `POST /sessions/{id}/suspend-resolve-blockers` | Resolve os bloqueios elegíveis e retorna o relatório de resolução. |
| `GET /sessions/{id}/working-context` | Retorna o contexto de trabalho da sessão. |
| `GET /sessions/{id}/git-status` | Retorna o status Git da sessão. |
| `DELETE /sessions/{id}/container-upgrade` | Cancela um upgrade de contêiner em andamento. |
| `POST /checkpoints/purge-untracked` | O JSON seleciona exatamente um entre `session_id` ou `all`; `dry_run` mostra uma prévia. Retorna o relatório de limpeza. |
| `POST /projects/create` | O JSON `{"repository":"owner/name","public":false}` cria um repositório no GitHub (privado por padrão) com o login do `gh` do computador do daemon e o salva como projeto; um simples `name` usa a conta desse login. Com `target_id` e `directory`, informados juntos para um destino bare, o repositório é clonado nessa pasta em vez disso. Retorna `repository`, `project` e `directory`; aquele dos dois últimos que não se aplica é null. Um 409 com o código `github_repository_exists` significa que o repositório já está no GitHub; repita a requisição com `use_existing` como `true` para continuar com ele. Consulte [espaços de trabalho e bundles](/pt-br/workspaces-bundles/). |
| `PATCH /workspaces/{id}` | O JSON `{"name":"new name"}` renomeia o espaço de trabalho; retorna 204. |
| `POST /workspaces/{id}/touch` | Marca o espaço de trabalho como usado recentemente; retorna 204. |
| `POST /workspaces/{id}/close` | Suspende as sessões que fazem parte dele e fecha o espaço de trabalho, retornando 204 quando o fechamento termina (ou um erro se a suspensão de alguma sessão falhar). |
| `DELETE /workspaces/{id}/close` | Cancela um fechamento em andamento; retorna 204. |
| `GET /workspaces/drafts` | Exige autenticação do terminal. Retorna os grupos de rascunhos dos espaços de trabalho. |
| `POST /workspaces/{id}/drafts/discard` | Exige autenticação do terminal. O JSON `{"draft_id":null}` descarta todos os rascunhos desconectados do espaço de trabalho; informe um ID para descartar um. Retorna `{"count":N}`. |
| `GET /drafts/{id}` | Exige autenticação do terminal. Retorna `session_id`, `text` e `revision` anulável. |
| `PUT /sessions/{id}/terminal-draft` | Exige autenticação do terminal. Campos JSON `client_id`, `owner_pid`, `revision` e `draft`; retorna 204. |
| `POST /sessions/{id}/read-receipt` | Exige autenticação do terminal. Campos JSON `client_id`, `workspace_id` e `through`; retorna `{"ordinal":N}`. Consulte [notificações](/pt-br/notifications/). |
| `GET /profiles/login-errors` | Retorna os erros de login dos perfis. |
| `GET /profiles/{id}/subagent-options` | Consulta `model` opcional; retorna as opções de modelo e de esforço de subagente de um perfil. |
| `GET /wiki/search` | Pesquisa o histórico com `q` e `limit` opcionais. Use `archive_error=true` para incluir `status.error` se a importação do arquivo falhar. |
| `POST /wiki/sync` | Por padrão, retorna o status da importação do arquivo. Use `native=true` para iniciar uma análise das sessões nativas ou acompanhar a análise em andamento e obter seu status. Cada operação tem seu próprio `epoch`. |
| `GET /wiki/sync/watch` | Parâmetros de consulta obrigatórios `epoch` e `after`; espera o status da sincronização e o retorna. |
| `GET /wiki/sessions/{id}` | Retorna as informações da sessão indexada, ou 404. |
| `GET /wiki/sessions/{id}/brief` | `max_chars` opcional; retorna `{"markdown":"..."}`. |
| `GET /wiki/sessions/{id}/hits` | `q` obrigatório; `context_messages` e `per_message_chars` opcionais; retorna os trechos correspondentes da transcrição. |
| `POST /wiki/sessions/{id}/restore` | O JSON exige `profile_id` e `target_id`; opcionais: `workspace_id`, `project_directory`, `model`, `effort`, `additional_mounts`, `resource_allocation` e `include_registration`. Retorna `session_id` e, quando pedido, `registered`. `additional_mounts`, `resource_allocation` e `include_registration` exigem autenticação direta por loopback. |
| `GET /prove?nonce=...` | Prova de identidade não autenticada: retorna `{"mac":"..."}` calculado com o token de loopback. Um nonce inválido ou ausente retorna 400; um token de loopback vazio retorna 404. |
