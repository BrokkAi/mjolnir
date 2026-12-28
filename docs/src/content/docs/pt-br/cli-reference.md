---
title: Referência da CLI
description: Comandos públicos do mj para o dashboard, a configuração, o diagnóstico, o login, a importação, os pontos de controle, o controle do daemon e a recuperação.
sourceHash: "e8736811f42c"
---

Executar `mj` sem um subcomando inicia o daemon do usuário quando necessário e abre o dashboard no terminal. Se não existir nenhum espaço de trabalho, ele cria um com o nome do diretório atual e o deixa pronto para uma nova sessão explícita. Caso contrário, ele abre o espaço de trabalho pedido ou o espaço de trabalho aberto mais recentemente. A interface do terminal precisa de pelo menos 60 colunas, e de 80 para que a barra lateral Sessões fique ao lado da conversa.

```text
mj [--instance <name>] [--workspace <name>] [command]
```

`mj --workspace <name>` sem comando abre o dashboard nesse espaço de trabalho. Quando aparece antes de um comando que trabalha em um espaço de trabalho, ela se aplica a esse comando. Ela não é uma opção global: os comandos que trabalham em um espaço de trabalho (`mj new`, `mj acp`, `mj sessions`, `mj events`, `mj resume` e `mj import`) também aceitam `--workspace <name>` depois do nome do comando, e os outros comandos a recusam nessa posição. `mj new` e `mj acp` a exigem. `mj sessions` e `mj events` mostram apenas esse espaço de trabalho quando ela é informada, e todos os espaços de trabalho quando não é. `mj import`, e `mj resume --history` quando importa a sessão de outra ferramenta, colocam a sessão nele e precisam dela quando a instância tem mais de um espaço de trabalho.

`--instance` (`-i`, ou `MJ_INSTANCE`) é global e executa uma cópia totalmente isolada — configuração, banco de dados, daemon e logs em `instances/<name>` (por exemplo, `mj -i dev daemon status`). Os comandos ocultos de worker, de broker e daemon-run são interfaces internas de implementação e foram omitidos aqui intencionalmente.

`--no-splash` (ou `MJ_NO_SPLASH`) desativa a tela de abertura.

O `mj acp` aparece em `mj --help`. Ele é o agente ACP que um programa inicia em
vez de um harness de código e está documentado em [Agente ACP](/pt-br/acp-agent/).

## Abrir uma interface

| Comando | Finalidade |
| --- | --- |
| `mj` | Abrir o dashboard no terminal ou se conectar a ele. |
| `mj --workspace <name>` | Abrir um espaço de trabalho específico. |
| `mj app` | Abrir o [aplicativo para desktop](/pt-br/desktop/). Quando ele não está instalado, baixar o instalador dele para esta versão, verificá-lo com a soma de verificação da versão e abri-lo. |
| `mj workspaces` | Abrir o gerenciador de espaços de trabalho no dashboard. |
| `mj workspaces list [--json]` | Listar os espaços de trabalho sem um terminal. |
| `mj workspaces create <name> [--json]` | Criar um espaço de trabalho ou selecionar o que já tem esse nome. |
| `mj go [--setup] [--global-default] [--path <daemon-host-path> \| <folder>]` | Abrir o dashboard em uma pasta (padrão: o diretório atual) com a conta e o destino memorizados para ela. `--setup` altera a configuração dessa pasta; `--global-default` também a torna o padrão para novos projetos. |
| `mj simple [<folder>]` | Abrir a última sessão Simple em execução da pasta ou iniciar uma imediatamente com o agente padrão ativado, o destino local `localhost` e uma cópia de trabalho isolada. Os comandos são combinações diretas com Ctrl, sem prefixo, portanto Ctrl+B continua disponível para o tmux. |

`mj go --path` indica um caminho de projeto no host do daemon e entra em conflito com o argumento de pasta.

Use `prefix+q` para se desconectar do dashboard sem parar o daemon nem nenhuma sessão. A [interface do terminal](/pt-br/terminal-surface/) documenta as teclas dele; o [visualizador web](/pt-br/web-viewer/) explica o acesso pelo navegador.

O `mj simple` é intencionalmente mais limitado que o `mj go`: ele não mostra o
assistente de perfil, destino, projeto ou revisão, não escolhe um destino
remoto ou de contêiner e não grava a receita fixa dele na configuração normal
do `mj go` da pasta. No modo Simple, `ctrl+q` desconecta, `ctrl+n` inicia outra
sessão, `ctrl+g` abre a lista de sessões e `ctrl+f1` lista todos os comandos.
Ctrl+B não é um prefixo nem um comando do Mjolnir.

## Controle do daemon

```text
mj daemon status
mj daemon stop [--force] [--suspend-sessions [--discard-untracked]]
mj daemon restart
mj daemon endpoint --json [--existing]
mj daemon afk on|off|status
mj daemon fence --to <destination> [--note <text>]
mj daemon unfence
```

- `status` exibe o PID do daemon, a versão, a hora de início, o número de clientes conectados, o estado do visualizador e a decisão de telemetria (coleta e envio, motivos de desativação, caminho da fila e número de eventos pendentes). Quando o visualizador está pronto, ele também exibe o URL e o código de acesso de seis dígitos; caso contrário, informa o estado desativado, iniciando, parado ou com erro.
- `stop` para o daemon controlador de forma ordenada. Os workers desconectados continuam em execução.
- `endpoint --json` exibe as credenciais de controle locais; `--existing` se recusa a iniciar um daemon. `afk` define ou informa a ausência do operador. `fence` para o daemon e marca o armazenamento desta instância como movido; `unfence` remove essa marca sem iniciá-lo.
- `stop --force` lida com um daemon que não responde; quando o daemon é executado em um contêiner, forçar uma parada também para os workers dentro desse contêiner. `--suspend-sessions` primeiro suspende as sessões ativas, e `--discard-untracked` permite descartar o estado não rastreado delas.
- `restart` substitui o daemon de forma ordenada pela build instalada do Mjolnir e se reconecta aos workers existentes. Ele se recusa quando a build do daemon em execução é mais recente que a dele; para voltar a uma build mais antiga, execute `mj daemon stop` primeiro.

## Hosts e imagens

```text
mj hosts [--host <name>] [--json]
mj image base --base <digest-ref> --platform <platform> [--user <user>] [--workdir <path>]
mj image build [--path <path>] [--bundle <id>] [--target <id>] [--name <name>] [--print]
mj image status [--path <path>] [--bundle <id>] [--target <id>]
```

`hosts` mostra as leituras de capacidade do daemon, opcionalmente filtradas por host ou destino. `image base` exibe um Containerfile; `build` compila, faz push e atribui uma imagem de projeto (`--print` apenas exibe a receita), e `status` compara as imagens publicadas com a receita atual.

## Hosts EC2 e migração do armazenamento

```text
mj ec2 create <instance-type> --cpus <n> --memory-gib <gib> --region <region>
mj ec2 list [--region <region>] [--aws-profile <profile>] [--json]
mj ec2 destroy <host> [--region <region>] [--aws-profile <profile>] [--force]
mj ec2 tune <host>
mj migrate <destination> [--dry-run]
```

O create do EC2 provisiona um host gerenciado; `--spot` solicita um host Spot avulso, e `--spot-max-price <USD/h>` define opcionalmente um preço máximo. Sem um máximo, o preço On-Demand é o limite. As recusas de capacidade Spot passam para o próximo tipo e a próxima zona na ordem de preferência; um preço máximo abaixo do preço Spot interrompe a busca, porque a AWS mantém essa solicitação aberta. Os hosts Spot não podem ser parados nem iniciados; a AWS pode recuperá-los com cerca de dois minutos de aviso, em regime de melhor esforço, e um monitor IMDSv2 envia o ponto de controle ao vivo e, quando ativada, a cópia keep no S3. `--auto-replace` com `--spot` também provisiona uma substituição e retoma as sessões interrompidas. O list mostra os hosts gerenciados e as operações não concluídas, o destroy encerra um host e remove os recursos dele, e o tune reaplica o ajuste do host. O create também aceita `--type` e `--zone`; execute `mj ec2 create --help` para ver todas as opções. `migrate` move o armazenamento da instância para um endereço SSH; `--dry-run` inspeciona sem alterar os hosts.

`--keep-s3` ativa a sincronização de `.mj/keep` com o S3 em destinos EC2 que não são Spot (no Spot ela é ativada por padrão). `--keep-bucket s3://bucket[/prefix]` escolhe um bucket e prefixo; `--keep-bucket off` desativa a sincronização. Retomar após a perda do host restaura e verifica os arquivos salvos antes de iniciar o worker. Veja [conteúdo do ponto de controle e recuperação no S3](/pt-br/durability/#arquivos-temporários-e-recuperação-do-ec2-s3).

## Diagnosticar a instalação

```text
mj doctor
mj doctor --json
mj doctor --smoke
mj doctor instructions --platform linux
mj doctor instructions --platform macos
```

O doctor verifica a compatibilidade da configuração, a autenticação dos harness, os binários do worker, os ambientes de execução de contêiner, os destinos SSH, os pré-requisitos da AWS e o suporte ao Apple container. Os resultados são classificados como pronto, aviso, corrigível ou não compatível.

`doctor instructions` exibe as etapas de preparação para um host Linux ou macOS. As skills de agente existentes ainda podem usar `mj setup instructions`.

`--json` emite um array legível por máquina. `--smoke` adiciona sondagens reais e descartáveis de pull/run onde um destino as aceita; execute-o depois de resolver as verificações corrigíveis comuns, porque ele pode baixar uma imagem e provisionar recursos de curta duração.

## Atualizar o Mjolnir

```text
mj update
mj update --json
```

Instala sem perguntar a versão mais recente do canal de instalação deste `mj`: o mesmo upgrade oferecido na verificação de inicialização. Não reinicia nada; o próximo comando `mj` que se conectar substitui o daemon em execução. `--json` imprime um objeto JSON com o resultado. Veja [Manter o Mjolnir atualizado](/pt-br/install/).

## Autenticar um perfil

```text
mj login
mj login --profile <profile-id>
mj login --profile <profile-id> --method <acp-method-id>
mj login --profile <profile-id> --cli
mj login --profile <claude-profile> --setup-token
```

O perfil só pode ser omitido quando exatamente um está configurado. O Mjolnir
instala ou reutiliza o mesmo harness na versão fixada que uma sessão usa, o
inicia como um agente ACP e pergunta quais métodos de autenticação ele anuncia.
Depois, executa o comando de um método `terminal`, usa uma ação de terminal
conhecida para uma ponte que descreve uma apenas em texto (OpenCode) ou conclui
um método do agente por meio do `authenticate` do ACP (Codex). Use `--method`
para escolher quando vários métodos forem oferecidos, ou `--cli` para pular o
ACP e executar o comando do harness encontrado no `PATH` exatamente como as
versões anteriores faziam. Se o harness não anunciar nenhum login ACP, o
Mjolnir também recorre a esse login por linha de comando. Um perfil que aponta
para o seu próprio diretório home do OpenCode ou do Muse entra pela CLI
instalada, de modo que o binário na versão fixada nunca é executado sobre um
banco de dados de login que não lhe pertence. O mesmo fluxo está disponível no
dashboard: Configurações → Perfis de agente, selecione um perfil e depois
**Entrar**. Um perfil que se autentica com uma chave de API, como um perfil DSH
ou um perfil do Codex com um provedor personalizado, não tem login, e o
`mj login` o recusa. Os controladores Windows nativos usam o caminho de login
pela CLI; o login pelo ACP está disponível no Unix (incluindo o WSL).
`--setup-token` é exclusivo do Claude: ele emite e armazena um token de
assinatura de longa duração para que os contêineres não disputem com o
controlador um token de atualização OAuth que é renovado.

Consulte [perfis e harness](/pt-br/profiles/) para os diretórios home, o tratamento de credenciais e as limitações dos ambientes de execução.

## Token do GitHub App

```text
mj github-token --owner <login>
mj github-token --repo <owner>/<repository> [--repo <owner>/<repository> ...]
```

Exibe um token de instalação válido no momento para o GitHub App configurado.
O daemon é dono do cache de tokens compartilhado; este comando não precisa da
chave privada no host de quem o chama. `--owner` retorna um token válido para a
instalação inteira. Uma ou mais flags `--repo` descobrem uma instalação e
limitam o token a esses repositórios; todos os repositórios selecionados
precisam pertencer à mesma instalação. O comando falha com uma mensagem clara
quando nenhum GitHub App está configurado. Trate a saída dele como um segredo.
Consulte [Credenciais do GitHub App](/pt-br/github-app/) para a configuração e
o uso na CI.

## Importar uma sessão nativa

```text
mj import <harness> (--session <uuid> | --latest) [options]
```

`<harness>` é um destes: `claude`, `codex`, `kimi`, `grok`, `muse`,
`opencode`, `dsh` ou `antigravity`. Do OpenCode são importadas sessões do banco
de dados SQLite dele, e do DSH, registros de sessão do dsh-acp.

| Opção | Significado |
| --- | --- |
| `--session <uuid>` | Importar uma sessão nativa pelo ID dela no harness. Mutuamente exclusiva com `--latest`. |
| `--latest` | Importar a sessão nativa modificada mais recentemente. |
| `--profile <id>` | Perfil cujo diretório home guarda a sessão. Necessária somente quando vários perfis ativados executam esse harness. |
| `--bundle <id>` | Associar um bundle de repositórios já configurado. |
| `--title <text>` | Definir o título exibido no dashboard. |
| `--allow-dirty` | Prosseguir quando as cópias de trabalho Git de origem têm alterações sem commit. |
| `--allow-dirty-local` | Alias de compatibilidade de `--allow-dirty`. |
| `--allow-omitted-non-git` | Confirmar que diretórios não Git ou temporários modificados serão omitidos. |
| `--review <off\|push>` | Definir o modo de revisão da sessão importada, substituindo os revisores globais. |
| `--reviewer MODEL[:EFFORT]` | Adicionar uma escolha de revisor; repita até três vezes. Os dois-pontos finais só separam um esforço quando ele é `minimal`, `low`, `medium`, `high`, `xhigh` ou `max` (por exemplo, `x:0:high` usa o modelo `x:0` e o esforço `high`). Dois-pontos no fim significam nenhum esforço e são removidos, portanto `foo:high:` seleciona o modelo `foo:high`. Outros sufixos, como `:free` ou `:latest`, continuam fazendo parte do ID do modelo. |
| `--workspace <name>` | Espaço de trabalho em que a sessão importada será colocada. Necessária quando a instância tem mais de um espaço de trabalho. |

A importação não altera a cópia de trabalho de origem nem a transcrição de origem do harness. A sessão importada começa suspensa e fica disponível em `prefix+g`.

Exemplos:

```sh
mj import codex --latest --bundle product
mj import claude --session 018f2d00-0000-7000-8000-000000000000 \
  --bundle product --title "Finish migration"
```

## Mover uma sessão ativa

```text
mj move --session <id> [--target <target-id>] [--profile <profile-id>]
        [--cpus <n> --memory-gib <gib>] [--clear-resources]
        [--queue discard|start] [--yes] [--json]
        [--dry-run] [--discard-untracked] [--abort-operation] [--skip <path>]...
        [--subagents native|mjolnir|none] [--orchestrators]
        [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
        [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
        [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
mj move-sources --session <id> [--cleanup <operation-id> --yes]
```

O move mantém a sessão lógica, o espaço de trabalho, a transcrição e o estado
recuperável do repositório enquanto reconstrói o ambiente de execução. É
necessário pelo menos um entre `--target`, `--profile` ou o tamanho do
contêiner; um seletor omitido mantém o valor atual. O destino precisa passar
pelas mesmas verificações de compatibilidade que a retomada.
Mover entre harness cria um resumo de transição de tamanho limitado a partir da
transcrição, em vez de copiar o estado privado do processo do harness.

Uma suspensão, e um Move que reconstrói o ambiente, mantêm apenas o estado Git:
branches, tags, stashes, commits, alterações preparadas e não preparadas em
arquivos rastreados e árvores de trabalho vinculadas dentro da cópia de
trabalho. Os arquivos não rastreados são perdidos, a menos que recebam
`git add` antes. Os arquivos ignorados pelo Git nunca são mantidos.
`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/` na cópia de trabalho) acompanha um
Move para outra máquina e não é salvo quando a sessão é suspensa. Um Move no
lugar mantém o ambiente, portanto os arquivos continuam no disco. Suspender uma
cópia de trabalho sem isolamento também deixa essa cópia de trabalho no disco.

Por padrão, o move herda o dimensionamento de recursos e os diretórios anexados
da origem. Os diretórios anexados continuam fazendo parte da seleção fixa do
espaço de trabalho, e `--clear-resources` descarta o dimensionamento herdado em
vez de mantê-lo.

O tamanho de um contêiner de destino vem, nesta ordem, de:
`--cpus N --memory-gib G` (as duas são exigidas juntas), do tamanho da origem ou do
tamanho memorizado do host de destino; caso contrário, dos mesmos 4 CPUs e 8 GiB
com que o `mj new` começa. Uma origem sem tamanho — uma sessão bare movida para
um contêiner — recebe, portanto, um contêiner dimensionado sem nenhuma flag, e
`--clear-resources` em um destino de contêiner significa esse mesmo padrão. A
confirmação exibe o tamanho de destino, portanto um tamanho escolhido pelo Move
pode ser lido antes da execução. Um host fixo (bare) mantém a própria CPU e a
própria memória, portanto as flags de tamanho são recusadas nele, e
`--clear-resources` é o que permite mover para ele uma sessão dimensionada.

As flags de tamanho sozinhas já são um Move: `mj move --session <id> --cpus 8 --memory-gib
16` redimensiona o contêiner no destino que a sessão já indica, sem
indicar novamente um perfil ou um destino.

`--subagents native` passa para a delegação do harness; `--subagents mjolnir`
usa as escolhas globais de tarefa em `[subagents.straightforward]` e, quando
configurado, `[subagents.subtle]`, ou informe uma substituição da sessão para
qualquer um dos tipos. `--subagent-straightforward M` e `--subagent-subtle M`
substituem de forma independente a escolha de tarefa correspondente nesta
sessão; cada tipo não especificado usa a escolha global dele. Qualquer uma das
substituições implica o Mjolnir. A flag `--subagent-*-effort` correspondente
exige a flag de modelo dela. Uma política omitida mantém a substituição da
sessão. `--subagents none` remove inteiramente as ferramentas de delegação;
todas as sessões a aceitam. Uma nova tentativa de um Move selado mantém a
política registrada; uma política explicitamente diferente é recusada.

Quando `[subagents].oracle` está configurado, todas as sessões que possuem um espaço de trabalho recebem automaticamente o oráculo somente leitura, independentemente da política de delegação. `--subagent-oracle M` substitui o modelo do oráculo nesta sessão. `--subagent-oracle-effort` exige `--subagent-oracle`, e `adaptive` é inválido.

Uma sessão que trabalha em uma cópia de trabalho bare em um host SSH não pode
ser movida para outra máquina. A árvore de trabalho dela é a própria cópia de
trabalho, portanto `--target` é recusado com
`this session's working tree lives on <host>; resume it there`. Uma sessão
assim pode trocar de perfil no lugar, ou ser movida para outro destino bare no
mesmo host; esse Move é a mesma troca de perfil no lugar, mantendo a cópia de
trabalho e sem transferir nenhum arquivo. Para continuar em outro lugar, faça
push da branch dela e inicie uma nova sessão a partir dessa branch. A mesma
regra se aplica a `mj resume --target`.

Quando o move reconstrói o ambiente em outro destino, ele transfere esse
snapshot Git relativo à origem e o `$MJ_KEEP_DIR` diretamente da origem para o
destino (passando pelo daemon apenas quando as duas máquinas não conseguem se
alcançar, sem gravar o snapshot no disco do daemon). Os arquivos não rastreados
e os arquivos ignorados pelo Git não são copiados. Estas flags controlam as
movimentações entre destinos:

- `--dry-run` inspeciona o espaço de trabalho, informa a rota de transferência e
  exibe quaisquer arquivos não rastreados, operações Git em andamento ou
  tamanhos de `$MJ_KEEP_DIR` sem mover nada.
- `--discard-untracked` consente em descartar os arquivos não rastreados ao
  mover uma cópia de trabalho gerenciada.
- `--abort-operation` permite continuar a movimentação se houver uma operação
  do Git em andamento (merge, rebase, cherry-pick, revert, `am` ou bisect).
  A operação não é mantida. As alterações sem commit em arquivos rastreados
  são salvas e os conflitos são tratados como alterações comuns.
- `--skip <path>` omite da transferência um caminho dentro de `$MJ_KEEP_DIR`.
  Repita-a para cada caminho. Os caminhos ignorados são excluídos quando uma
  origem gerenciada é desativada e permanecem no disco em uma cópia de trabalho
  sem isolamento.

As origens de move legadas mantidas por versões anteriores continuam podendo
ser inspecionadas com `mj move-sources --session <id>` (JSON). Para excluir
uma, passe o ID da operação dela como `--cleanup <operation-id>` e confirme com
`--yes`; `--cleanup` sem `--yes` é recusado.

Uma invocação interativa prepara o destino e pede confirmação. `--yes` confirma
a interrupção para uso sem supervisão, mas não escolhe o que fazer com o
trabalho na fila. Se houver comandos pendentes, o uso sem supervisão precisa
passar `--queue discard` ou `--queue start`; discard é o padrão apenas em uma
confirmação interativa. Com `start`, os comandos são aceitos na ordem original
depois que o destino fica pronto. O prompt ativo interrompido nunca é
repetido.

A saída para pessoas informa o ID da operação e o progresso das fases. `--json`
suprime o progresso no stdout e emite um único objeto final contendo o ID da
operação, o ID da sessão, o perfil e o destino resolvidos, o resultado e
qualquer orientação de recuperação. As falhas retornam um status diferente de
zero. Ctrl-C pede o cancelamento ao daemon; desconectar um cliente não cancela
um move desconectado.

## Fazer upgrade do contêiner de uma sessão

```text
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

O primeiro comando mostra uma prévia da imagem atual inspecionada, do destino
selecionado e do aviso de preservação. A confirmação coloca na fila uma
solicitação durável; o trabalho aceito termina antes que a substituição
comece. As montagens do espaço de trabalho e do cache de compilação são
mantidas. Os arquivos da camada gravável, incluindo pacotes instalados
manualmente, podem ser perdidos. Um ponto de controle não preserva o ambiente
inteiro. As solicitações pendentes sobrevivem à substituição do daemon e podem
ser canceladas antes que a substituição comece. Os layouts de armazenamento não
compatíveis falham antes que o worker seja parado. O **Reiniciar o agente**
normal mantém o contêiner existente e o sistema de arquivos dele.

## Recuperar recursos não rastreados

```text
mj recover scan [--json] [--all-instances]
mj recover adopt --session <id> --target <id> [--resource <name>] [--profile <id>] [--bundle <id>] [--all-instances]
mj recover destroy --session <id> --target <id> [--resource <name>] --confirm <id> [--all-instances]
```

- `scan` lista os workers gerenciados pelo Mjolnir que existem em um destino, mas estão ausentes do estado do controlador. Por padrão, ele lista apenas os workers que esta instância do Mjolnir criou (o nome de `--instance`, ou uma impressão digital do diretório de dados). `--all-instances` também lista os workers criados por outras instâncias e os workers de builds mais antigas que não têm marca de instância; a saída simples mostra qual instância criou cada um.
- `adopt` sonda um worker e o adiciona de volta ao estado. `--profile` e `--bundle` só são necessárias para workers current-v1 mais antigos, criados antes que os marcadores de posse fossem registrados. Adotar um worker de outra instância ou de uma instância desconhecida exige `--all-instances`.
- `destroy` exclui um recurso gerenciado não rastreado. `--confirm` precisa repetir exatamente o ID da sessão para dificultar exclusões acidentais, e um worker de outra instância ou de uma instância desconhecida é recusado sem `--all-instances`.
- `--resource` recebe o nome da última coluna de `scan`. O `destroy` precisa dessa flag para remover um contêiner ou uma instância EC2. Somente um worker em um host SSH bare, sem contêiner nem instância EC2, é destruído sem essa flag. Sem `--resource`, o `destroy` não altera nada e mostra o comando completo para cada contêiner ou instância que poderia remover, o que impede que uma lista desatualizada do `scan` leve à remoção de um recurso que você não indicou. O `adopt` precisa de `--resource` quando uma sessão tem mais de um contêiner ou instância EC2 no destino, por exemplo após uma movimentação interrompida, ou quando o único recurso foi ou pode ter sido criado por meio de outro destino. Nesses casos, sem essa flag, o `adopt` para, lista os nomes e não altera nada. O `adopt` verifica o que existe no momento da execução: se o `scan` listou dois recursos e um deles deixou de existir, o `adopt` sem `--resource` atua sobre o outro, então indique o que você quer. `--resource` também permite atuar sobre um worker por meio de um destino diferente daquele em que o `scan` o lista.

Inspecione a saída de `scan` antes de adotar ou destruir qualquer coisa. Consulte [recuperação de sessões](/pt-br/sessions/#recuperar-um-worker-órfão) e [durabilidade](/pt-br/durability/) para as garantias relacionadas.

## Conduzir uma sessão a partir de outro agente

```text
mj workspaces list [--json]
mj workspaces create <name> [--json]
mj new (--workspace <name> | --workspace-id <id>) [--profile <id>] [--target <id>] [--bundle <id>]
       [--project-directory <path>] [--at <sha> [--no-later-history]]
       [--branch <name>] [--base <revision>]
       [--title <text>]
       [--model <name>] [--effort <name>] [--subagents native|mjolnir|none] [--orchestrators]
       [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
       [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
       [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
       [--review <off|push>] [--reviewer MODEL[:EFFORT]]...
       [--ignore-notifications]
       [--no-project-memory] [--no-github-events] [--no-github-credentials] [--cpus <count>] [--memory-gib <GiB>]
       [--prompt-file <path>] [<prompt>|-] [--json]
mj prompt --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>]
          [--timeout <seconds>] [--return-on-input] [--json]
mj event --session <id> [--key <key>] [--wake] <text>
mj clear-queue --session <id> [--command-id <id>] [--json]
mj notices --session <id> [--json]
mj trace --session <id> [--json]
mj message --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>] [--json]
mj wait --session <id> [--turn <turn-id>] [--timeout <seconds>] [--return-on-input] [--json]
mj transcript --session <id> [--after-seq <seq>] [--limit <count>]
             [--role <role>]... [--finished-only] [--json]
mj diff --session <id> [--base <revision>] [--json] [<path>...]
mj export --session <id> [--kind patch|branch|bundle] [--branch <name>]
           [--out <path>] [--json]
mj fetch --session <id> --path <path> [--stdout | --ls] [--json]
mj sessions [--session <id>] [--all] [--workspace <name>] [--target <id>] [--host <name>] [--json]
mj suspend --session <id> [--discard-untracked] [--abort-operation]
           [--history-only] [--fix-blockers] [--without-checkpoint] [--dry-run] [--yes] [--json]
mj restart --session <id> [--json]
mj purge-untracked (--session <id> | --all) [--dry-run] [--json]
mj destroy --session <id> [--json]
mj resume (--session <id> | --history <history-id>)
          [--profile <id>] [--target <id>] [--workspace-id <id>] [--workspace <name>]
          [--queue start|discard] [--json]
mj interrupt-turn --session <id> [--json]
mj review start --session <id> [--json]
mj review status --session <id> [--json]
mj review show --session <id> [--review <id>] [--json]
mj stop-task --session <id> (<task-id> | --all) [--json]
mj api-info [--json]
mj api-token
mj events [--session <id>] [--workspace-id <id>] [--workspace <name>] [--after-seq <seq>]
mj usage --session <id> [--after-seq <seq>] [--limit <count>] [--json]
mj put-file --session <id> --path <workspace-relative path> [--overwrite] [--json] <source>|-
mj elicitations --session <id> [--json]
mj respond --session <id> --elicitation <id> [<response JSON>|-] [--response-file <path>]
mj models [--profile <id>] [--model <name> | --unrestricted] [--with-disabled] [--json]
mj quota [--profile <id>] [--refresh] [--with-disabled] [--json]
mj set-config --session <id> [--key <key> --value <value>] [--json]
mj mcp add <name> [--env KEY=VALUE]... [--env-from-env KEY[=SOURCE]]...
         [--env-from-secret KEY[=SECRET]]... -- <command> [args]...
mj mcp list [--json]
mj mcp remove <name>
mj ui pane (sessions | targets | profiles) (minimized | standard | maximized) [--json]
mj ui show <session-id> [--right | --below] [--json]
mj ui settings <path>=<value>... [--json]
```

O `mj sessions` exibe o ID, o STATE e o TITLE de cada sessão e, em seguida, uma linha recuada com o destino, o host e o perfil dela. O host é a máquina para a qual o destino da sessão aponta agora. `--target <id>` lista apenas as sessões nesse destino, e `--host <name>` apenas as sessões nessa máquina; as duas usam os nomes que o `mj hosts` mostra. Uma frota de instâncias EC2 aparece como um único host, portanto selecione as sessões de uma frota com `--target`. Um nome que o `mj hosts` não lista falha com os nomes conhecidos em vez de exibir uma lista vazia.

`mj trace --session <id>` usa o ID completo da sessão mostrado por `mj sessions` para exibir uma cronologia UTC finita dos eventos preservados no banco de dados, da transcrição (incluindo ferramentas), dos avisos, dos logs de diagnóstico locais correspondentes e do log do worker local quando disponível. As entradas da transcrição aparecem no horário de criação com seu estado final ou mais recente. Os logs locais do worker, incluindo arquivos antigos, são lidos como estão, com um registro sem horário por linha na ordem do arquivo. Eles aparecem primeiro, com `-` em texto ou sem o campo `time` em JSON. Ele lê a instância local sem iniciar o daemon e não busca logs remotos. A saída em texto mostra uma prévia do conteúdo. `--json` emite um objeto JSON por linha com o corpo completo das transcrições armazenadas e `detail_error` para detalhes indisponíveis. Os logs compartilhados devem começar com `# mj-log-v2` e conter os IDs exatos de sessão fornecidos por quem os escreve. O comando ignora arquivos compartilhados antigos e avisa na saída de erro padrão se eles mencionarem o ID solicitado. Resumos de perda de logs compartilhados também geram avisos na saída de erro padrão. A saída pode conter informações privadas. Revise-a antes de compartilhá-la.

Se o worker reiniciar durante a leitura, algumas linhas podem se repetir, faltar ou misturar a saída de duas execuções. Quando o `mj trace` detecta a rotação dos logs, ele exibe um aviso e omite os logs do worker. Execute o comando novamente após a reinicialização para obter uma visão atualizada.

`mj new --at <sha>` inicia o espaço de trabalho com o checkout feito nesse ID
de commit completo no repositório principal do bundle, antes do primeiro
prompt. Ele exige `--bundle`. Com `--at`, `--branch <name>` cria essa nova
branch no commit; sem `--branch`, o HEAD fica destacado. Sem `--at`,
`--branch <name>` seleciona uma branch existente para fazer checkout em um novo
clone isolado; caso contrário, o clone começa na branch padrão do remoto.
`--base <revision>` registra a base de diff para o `mj diff` quando ela não
deve ser `--at`; o padrão é `--at`, e ela não move a cópia de trabalho. Um
clone local resolve a base no repositório de origem, enquanto um clone de rede
a resolve a partir do histórico Git obtido por fetch. Uma base não pode ser
combinada com uma sessão executada diretamente no diretório selecionado.

`mj new --at <sha> --no-later-history` dá ao espaço de trabalho o histórico
completo até esse commit e o commit de `--base`, e nada posterior. Use-o quando
o agente não puder ver o que aconteceu depois de um commit, por exemplo para
revisar um pull request como ele estava. Consulte
[Iniciar sem o histórico posterior](/pt-br/api-reference/#iniciar-sem-o-histórico-posterior) para
saber o que o espaço de trabalho contém e o que o agente ainda pode alcançar.
`--base` precisa então ser um ID de commit completo, e o bundle precisa ter um
único repositório. `mj resume` e `mj move` mantêm o limite: o espaço de
trabalho recebe de volta apenas esse histórico e o trabalho da própria sessão.

```text
mj new --workspace eval --bundle product --target builder \
  --at 0123456789abcdef0123456789abcdef01234567 --no-later-history \
  --base 89abcdef0123456789abcdef0123456789abcdef --branch review/pr-670
```

- `mj new` sem `--profile` ou `--target` usa o padrão salvo para o que estiver
  faltando (o par que `GET /api/v1/options` informa como `default`).
  O `mj new` nunca altera esse padrão, a escolha de subagente memorizada nem o
  que o próximo formulário de nova sessão do dashboard pré-seleciona. Somente
  as inicializações interativas (o dashboard, `mj go`, `mj simple` e o
  formulário web ou do celular) fazem isso.
- O `mj new` entrega as notificações da sessão por padrão. Passe
  `--ignore-notifications` para suprimir as notificações dessa sessão.
- `mj new --model <name>` escolhe o perfil ativado e utilizável que oferece
  exatamente esse modelo com a maior folga de cota em relação aos horários de
  renovação dela e depois inicia a sessão nele. Ela entra em conflito com
  `--profile`; o perfil padrão salvo desempata as cotas. Se `--effort` for
  informado, o perfil selecionado precisa oferecer exatamente esse esforço para
  o modelo, ou a solicitação falha.
- `mj new --subagents native|mjolnir|none` seleciona a delegação. Quando
  omitida, o Mjolnir é o padrão. Se a delegação do Mjolnir não estiver
  configurada ou estiver indisponível, a sessão usa `native` nos harness com
  delegação nativa e `none` no Antigravity, com um aviso no stderr. Um
  `--subagents mjolnir` explícito ou `--orchestrators` exige que a delegação do
  Mjolnir esteja disponível.
  Um perfil nomeado do Antigravity recusa uma escolha `native` explícita.
  Todos os perfis aceitam `none`, que desativa a delegação.
  A delegação do Mjolnir aceita sessões principais do Claude, Codex, DSH, OpenCode e
  Antigravity e exige uma escolha em `[subagents.straightforward]` ou uma
  substituição da sessão. A escolha para o tipo sutil é opcional. Configure as escolhas
  globais em config.toml ou na TUI, em Configurações → Subagentes.
  `--subagent-straightforward M` e `--subagent-subtle M` substituem apenas o
  tipo de tarefa indicado; um tipo não especificado usa a escolha global dele.
  Qualquer uma delas implica `--subagents mjolnir` e não pode ser combinada com
  `native` ou `none`. Cada flag de esforço exige a flag de modelo
  correspondente; um esforço omitido usa o padrão do harness, e `adaptive` é
  inválido. As flags descontinuadas `--subagent-model` e
  `--subagent-effort` falham com uma orientação para usar as quatro flags por
  tipo. `single-model` e `all-models` continuam sendo rejeitados.
  Quando os dois tipos estão configurados, cada criação de subagente seleciona
  `straightforward` ou `subtle`. Com apenas o tipo simples configurado, a
  ferramenta de criação omite o campo de tipo de tarefa, e todos os filhos usam
  a escolha do tipo simples. Consulte os [tipos de tarefa dos
  subagentes](/pt-br/profiles/) para ver como as sessões principais encaminham o
  trabalho. O Mjolnir escolhe pela cota um perfil ativado que ofereça o modelo
  e o esforço dela.
- Quando `[subagents].oracle` está configurado, todas as sessões que possuem um espaço de trabalho recebem automaticamente o consultor somente leitura acessível pela ferramenta `ask_oracle`, independentemente da política de delegação ou do harness. `--subagent-oracle M` substitui o modelo nesta sessão; `--subagent-oracle-effort` o exige, e `adaptive` é inválido.
- `mj new --review off|push` define o modo de revisão da sessão, substituindo
  `[review]`. `mj import <harness>` aceita a mesma opção para a sessão que ele
  adota. Repita `--reviewer MODEL[:EFFORT]` até três vezes para escolher os revisores. Consulte
  [configurações por sessão](/pt-br/turn-review/#configurações-por-sessão). Uma lista global de revisores vazia significa nenhum revisor; escolha linhas ou pressione **Configurar automaticamente** em Configurações → Revisão de código.
- `mj new --no-project-memory` inicia a sessão sem memória de projeto: nada da
  memória de projeto do espaço de trabalho é colocado no contexto inicial do
  agente, e nenhum diretório de memória para gravação é oferecido ao harness.
  Os subagentes dela também não recebem nenhum. Use-a quando uma sessão precisar
  ver apenas a cópia de trabalho e o prompt dela, como acontece em uma execução
  de avaliação. Sem a flag, a sessão carrega a memória de projeto do espaço de
  trabalho como antes. Consulte
  [memória de projeto](/pt-br/workspaces-bundles/#o-que-o-agente-vê).
- `mj new --no-github-events` impede que o observador do GitHub registre a
  sessão como destino de entrega. Os subagentes dela herdam a flag. Esse é o
  único efeito da flag. `[github.watch] enabled` controla a produção de eventos
  do GitHub independentemente de `[jev]`.
- Em um destino de contêiner, o `mj new` dá à sessão o mesmo limite de CPU e de
  memória que o dashboard e o visualizador web selecionam: o tamanho escolhido
  por último para esse host ou, caso contrário, 4 CPUs e 8 GiB. Os novos
  contêineres precisam de pelo menos 2 CPUs e 4 GiB. A sobrealocação de CPU
  produz um aviso no stderr, e a inicialização prossegue. A sobrealocação de
  RAM também prossegue com um aviso no Docker e no Podman, inclusive no macOS.
  Somente os destinos Apple `container` recusam a sobrealocação de RAM, porque
  as VMs deles não devolvem a memória liberada ao macOS. A retomada e o move
  compartilham essa política. `--cpus <count>` e `--memory-gib <GiB>`
  substituem qualquer um dos dois. Os outros destinos recusam as duas opções.
- `--return-on-input` faz `mj prompt` e `mj wait` retornarem assim que o
  agente pede uma entrada estruturada, com o resultado `input_required`.
  Responda com `mj elicitations` e `mj respond` e depois espere novamente.
- Por padrão, o `mj transcript` omite as entradas `tool` e `terminal`. Repita
  `--role` para selecionar vários tipos de entrada entre `user`, `agent`,
  `thought`, `tool`, `terminal`, `plan`, `plan_proposal` e `system`. Para
  incluir todos os tipos, liste os oito papéis; não existe uma flag
  `--all-roles`. `--finished-only` seleciona mensagens do agente fechadas e só
  pode ser combinada com `--role agent`; ela implica o papel `agent` quando
  nenhum papel é informado.
- O `mj events` exibe os eventos duráveis da sessão como JSON delimitado por
  linhas, acompanhando novos eventos até que você o interrompa. `--after-seq`
  primeiro repete a partir dessa sequência.
- O `mj usage` lê o uso de tokens registrado de uma sessão.
- O `mj put-file` envia um arquivo, ou a entrada padrão com `-`, para o espaço
  de trabalho de uma sessão ociosa. Ele se recusa a substituir um arquivo, a
  menos que você passe `--overwrite`.
- O `mj fetch` copia um arquivo, ou um diretório como arquivo zip, do destino
  de uma sessão para esta máquina e exibe onde ele foi parar. Veja abaixo.
- O `mj models` lista os modelos e esforços que um perfil oferece, depois de
  aplicada a lista de permissões `models` do perfil; `--unrestricted` lista
  tudo o que o harness anuncia. Sem `--profile`, ele agrega todos os perfis
  ativados: uma linha por modelo, normalizada entre provedores, indicando os
  perfis que o oferecem; `--with-disabled` inclui os perfis desativados na
  agregação.
  Os perfis com cobrança por uso
  incluem as tarifas conhecidas por milhão de tokens; os modos de cobrança por
  assinatura e desconhecidos são rotulados sem preços por token. O JSON inclui
  um campo `billing` e um objeto `price`, ou `null`, para cada modelo.
- `mj hosts [--host <name>] [--json]` exibe a leitura mais recente do daemon
  sobre CPU, memória e disco de cada host: uma linha por host físico ou frota
  EC2, com os destinos que o compartilham. Execute-o antes de criar uma sessão
  em uma máquina ocupada, ou a partir de um script que escolhe um destino.
  `--host` aceita um host ou um dos nomes de destino dele. Ele lê a última
  amostra do daemon e não contata o próprio host, portanto os números do
  dashboard podem diferir em uma atualização.
- O `mj quota` exibe a leitura de cota mais recente do daemon para cada perfil
  ativado, ou para um com `--profile`: o modo de cobrança, cada janela
  informada com o que resta e a renovação dela, e há quanto tempo o valor foi
  obtido. Um perfil cuja cota não pode ser lida diz por quê. `--refresh` pede ao
  daemon que sonde novamente e espera o novo ciclo antes de exibir.
  `--with-disabled` inclui os perfis desativados, pedindo ao daemon uma
  sondagem avulsa dos que não têm leitura.
  O JSON traz o relatório completo de cada perfil
  para scripts que reduzem o ritmo antes que um perfil se esgote.
- O `mj set-config` aplica as configurações de sessão que o usuário pode
  definir e que o harness anuncia, como o modelo ou o esforço. A política de
  permissões do destino é dona das configurações de permissão; use o modo de
  planejamento para entrar em Plan ou sair dele.
  Sem `--key` e `--value`, ele lista as configurações que o agente da sessão
  oferece, com as opções delas.
- O `mj mcp` adiciona, lista ou remove os servidores MCP stdio que todas as
  sessões recebem além dos do próprio Mjolnir. `add` recebe o comando e os
  argumentos dele depois de `--`, e `--env-from-secret KEY` mantém uma
  credencial em `secrets.toml`. As novas sessões recebem uma alteração
  automaticamente; aplique-a a uma sessão em execução com `mj restart` ou a uma
  parada com `mj resume`. Um servidor precisa estar instalado no destino da
  sessão. Consulte [servidores MCP](/pt-br/profiles/#servidores-mcp).
- O `mj ui` altera o que um dashboard aberto mostra, como se você tivesse
  pressionado as teclas, para que um agente a quem você pede para "maximize the
  Profiles pane" ou "turn the bell off" possa fazer isso por você. `pane` define
  o tamanho de um painel de apoio. `show` abre uma sessão na conversa principal,
  ou em um novo painel à direita ou abaixo dela. `settings` abre Configurações
  na página da primeira alteração, com todas as alterações preenchidas, mas não
  salvas: revise-as e pressione Salvar, ou pressione Esc para descartá-las. Os
  caminhos são as chaves do arquivo de configuração unidas por pontos, como
  `notify.bell=false`, `theme=dark` ou `advanced.auto_afk_minutes=30`. Um valor
  que pode ser lido como JSON é usado como JSON, e qualquer outro como texto; e
  `null` limpa um campo. A solicitação inteira é verificada primeiro: uma
  configuração ou um valor desconhecido é recusado com o motivo, e nada muda.
  Sem nenhum dashboard aberto, o comando falha e avisa isso. Uma solicitação
  que chega enquanto uma caixa de diálogo está aberta espera até que ela seja
  fechada.

O `mj diff` exibe um diffstat dos arquivos rastreados e uma lista separada dos
arquivos não rastreados. Passe um ou mais caminhos relativos à raiz da cópia de
trabalho para ver um patch unificado desses arquivos rastreados. O patch inclui
as alterações com commit, preparadas e não preparadas. Use `--` antes de um
caminho que começa com hífen. Use `mj fetch` para ler os arquivos não
rastreados.

A comparação usa a base de inicialização registrada. Passe `--base` para
comparar com outro commit ou revisão Git sem alterar a base registrada. Uma
revisão desconhecida é recusada. `--json` inclui os IDs dos commits `base` e
`head` resolvidos. Um resumo também inclui os arquivos rastreados e as
contagens de linhas deles, até 500 caminhos não rastreados e a contagem total
de não rastreados.

Quando `head_descends_from_base` é false, o HEAD da sessão não é mais um
descendente da base, portanto o diff inclui alterações de histórico além do
trabalho da sessão. No modo texto, o `mj diff` informa isso na saída de erro
padrão.

Toda sessão fica em um espaço de trabalho que o dashboard e o visualizador web
listam, portanto o `mj new` precisa de `--workspace <name>` (ou
`--workspace-id <id>`). Sem isso, o `mj new` falha, lista os espaços de
trabalho da instância com as contagens de sessões deles e diz como criar um.
Uma instância nova não tem nenhum espaço de trabalho. Execute `mj workspaces
create <name>` primeiro. Ele seleciona o espaço de trabalho quando o nome já
existe, portanto um script pode executá-lo todas as vezes:

```sh
mj workspaces create agents
mj new --workspace agents --project-directory . "Fix the failing test"
```

O dashboard no terminal ainda dá ao primeiro espaço de trabalho o nome do
diretório em que foi iniciado. Um armazenamento de uma versão anterior que
guarda sessões criadas sem espaço de trabalho as lista em um espaço de trabalho
chamado `default`.

O `mj sessions` lista as sessões de nível superior por padrão. Adicione `--all`
para incluir os subagentes do Mjolnir.

Estes comandos executam uma sessão do Mjolnir como subagente: o `mj new` a
inicia com um primeiro prompt e exibe o id dela, o `mj wait` bloqueia até que o
turno termine e exibe o resultado, o tempo decorrido, o número de chamadas de
ferramenta e a mensagem final do agente, e o `mj prompt` faz as duas coisas
para o prompt seguinte. Um prompt vem do argumento posicional, de
`--prompt-file` ou da entrada padrão quando o argumento é `-`; o `mj message`
recebe o texto dele da mesma forma.

Cada comando tem um único comportamento: o `mj prompt` sempre espera, e o
`mj message` nunca espera.

`mj prompt --session <id> <text>` envia o texto como o seu prompt e espera
esse turno terminar. Antes de esperar, ele exibe `turn N` na saída de erro
padrão, de modo que, se a espera for interrompida, você pode continuar com
`mj wait --session <id> --turn N`. Com `--json`, a saída padrão contém apenas o
resultado da espera. `--command-id <id>` torna o envio seguro para tentar de
novo: depois de uma resposta ambígua, execute o mesmo comando com o mesmo ID e
você obtém o mesmo turno, não um segundo prompt. A flag descontinuada `--wait`
ainda é aceita e não altera nada. Como um prompt enviado dessa forma é lido
exatamente como se fosse seu, o `mj prompt` se recusa a ser executado dentro de
uma sessão (quando `MJ_SESSION_ID` está definida); um agente envia com
`mj message` e continua com `mj wait`.

`mj message --session <id> <text>` envia e retorna. A partir do seu próprio
shell (`MJ_SESSION_ID` não definida), ele envia o texto como o seu prompt,
exatamente como o `mj prompt` faz: a sessão inicia um turno com ele, o recebe
no turno em execução ou o coloca na fila. Ele exibe `turn N`; continue com
`mj wait --session <id> --turn N` quando quiser o resultado. `--command-id <id>`
o torna seguro para tentar de novo da mesma forma. Dentro de uma sessão
(`MJ_SESSION_ID` definida), o `mj message` envia uma mensagem para outra sessão
de nível superior, ou para um dos subagentes de quem chama. As mensagens de
sessões mostram o título e o ID completo do remetente, com uma instrução de
resposta, e `--command-id` identifica a mensagem entre as tentativas.

A primeira linha de uma espera diz como o turno terminou, com as mesmas
palavras de `mj sessions --session <id>`, por exemplo
`turn finished (completed, end of turn) in 5.3s · 4 tool calls` ou
`turn error (failed: harness inactive) in 30.3s`. A contagem de chamadas de
ferramenta aparece quando o turno fez alguma. A linha não traz nenhum número de
turno: o número que o `mj prompt` e o `mj message` exibem é o identificador que
o `mj wait --turn` recebe, não uma contagem. Com `--json`, o campo
`stop_reason` mantém a grafia do próprio harness, como `EndTurn`, e `turn_id` e
`tool_calls` são campos separados.

O `mj wait` responde a uma de duas perguntas:

- `mj wait --session <id> --turn <turn-id>` espera até que esse turno tenha
  terminado e diz como. O ID do turno é o número que o `mj new` e o
  `mj message` exibem. Uma nova tentativa do turno pelo servidor faz parte dele,
  mas nada que inicie um novo trabalho faz: nem um turno que o agente inicia por
  conta própria, nem um trabalho em segundo plano que ele deixou em execução.
  Quando a sessão ainda está ocupada no momento em que a espera responde, a primeira linha termina com o que ela está fazendo, nas palavras do dashboard,
  por exemplo
  `turn finished (completed, end of turn) in 5.3s; the session is not idle: [BG 2m10s]`.
  `--json` traz isso como `next`.
- `mj wait --session <id>` sem `--turn` espera até que a sessão se estabilize:
  o agente está ocioso, nada está na fila e a sessão pode receber um prompt.
  Isso inclui os turnos que o agente inicia por conta própria, portanto ele pode
  continuar esperando muito tempo depois que o turno do seu prompt terminou.
  Para saber quando o turno do seu prompt terminou, passe `--turn` ou use o
  `mj prompt`.

O `mj resume` continua uma sessão que o `mj suspend` suspendeu. A sessão mantém
o id, a transcrição e o trabalho dela; o Mjolnir provisiona um novo destino e
restaura o ponto de controle verificado. Todos os seletores são opcionais: o
próprio registro da sessão fornece o perfil, o destino e o espaço de trabalho,
portanto `mj resume --session <id>` é o comando inteiro para continuar de onde
você parou. `--profile` e `--target` retomam em outro lugar, e `--queue` decide
se os prompts que estavam na fila quando a sessão foi suspensa são iniciados ou
descartados (`start` por padrão).

`mj resume --history <history-id>` continua uma sessão encontrada no índice de
histórico, não importa quem a executou, para que um agente que procurou um
trabalho anterior não precise decidir que tipo de linha encontrou. O Mjolnir
segue um de três caminhos e diz qual seguiu. Uma sessão do Mjolnir da qual ele
ainda tem um registro é retomada exatamente como `--session` a retoma. Uma
sessão do Mjolnir cujo registro foi destruído pelo job de arquivamento é
restaurada: uma nova sessão começa com um resumo de transição compactado a
partir da transcrição indexada, usando `--profile` e `--target` quando
informados e, caso contrário, o perfil e o destino registrados no índice. A
sessão de outra ferramenta (Claude Code, Codex, Kimi Code, Grok Build, Muse) é
importada do próprio diretório home desse harness e depois retomada, o que
exige que a sessão ainda esteja lá; o erro indica o caminho indexado para que
você possa importá-la manualmente se ela não estiver. `--history` e `--session`
são mutuamente exclusivas, e `--json` responde com `action` (`resume`,
`restore` ou `import`), `session_id` e `wiki_id`.

`mj sessions --session <id>` também aceita um ID de histórico. Um id que não
indica nenhuma sessão do Mjolnir é procurado no índice e informado como `mine`,
`archived` ou `native`, com a ferramenta, o caminho indexado e o id da sessão
do Mjolnir quando houver um, para que um agente possa explicar o que encontrou
antes de continuar.

O comando responde assim que o daemon assume a sessão, porque restaurar um
arquivo leva minutos. Continue com `mj wait --session <id>`, que bloqueia
enquanto a retomada é executada e informa o motivo se ela falhar, e depois com
`mj set-config`, `mj prompt` e `mj message`, como para qualquer sessão ativa.
Uma sessão que já está em execução é recusada: suspenda-a primeiro. O
`mj move` é o comando para uma sessão ativa que deve continuar em outro lugar.

`mj sessions --json` e `mj sessions --session <id> --json` incluem
`background_tasks`, com o `id` opaco, o `command`, o `started_at_ms` e o
`can_stop` de cada tarefa. Use `mj stop-task --session <id> <task-id>` para
parar uma tarefa, ou `--all` para pedir a parada de todas as tarefas que podem
ser paradas listadas no momento. As tarefas não compatíveis são ignoradas e
informadas. Com `--json`, o resultado contém `session_id`, `accepted_task_ids`,
`skipped_task_ids` e um objeto `failures` que associa IDs de tarefa a erros.
Todas as paradas selecionadas são tentadas; qualquer falha faz o comando
terminar com status diferente de zero. A aceitação não estabelece que a tarefa
terminou: inspecione a sessão novamente para confirmar que ela desapareceu.

O `mj suspend` salva uma cópia de recuperação verificada e libera o ambiente. A
cópia mantém apenas o estado Git: branches, tags, stashes, commits, alterações
preparadas e não preparadas em arquivos rastreados e árvores de trabalho
vinculadas. Os arquivos não rastreados são perdidos, a menos que recebam
`git add` antes. Os arquivos ignorados pelo Git nunca são mantidos.
`$MJ_KEEP_DIR` não é salvo. Uma cópia de trabalho sem isolamento permanece no
disco quando o worker dela é removido. Passe `--dry-run` para inspecionar os
arquivos não rastreados, as operações Git em andamento e o tamanho estimado do
snapshot sem suspender; passe `--discard-untracked` ou `--abort-operation` para
dar consentimento explícito a essas perdas em uma cópia de trabalho
gerenciada; passe `--without-checkpoint` (adicionando `--yes` quando não existe
nenhum ponto de controle anterior) para parar uma sessão e liberar o ambiente
dela sem salvar um novo ponto de controle. O `mj suspend` informa a aceitação;
continue com `mj wait --session <id>` para observar a conclusão ou uma falha
informada. Os subagentes do Mjolnir ativos de uma sessão são parados sem uma
cópia de recuperação própria, e somente a sessão é suspensa. Quando alguns
deles ainda não entregaram os relatórios, o `mj suspend` exibe um aviso na
saída de erro padrão, como
`warning: 2 sub-agents have not handed back; suspending stops them`. Com
`--json`, a resposta traz `stopped_subagents`, `subagents_not_handed_back` e
`warning` (omitido quando não há nenhum). Quando a sessão é retomada, o agente
dela é informado sobre quais subagentes foram parados. O `mj interrupt-turn`
interrompe apenas o turno atual e mantém a sessão disponível para outro prompt.
`mj restart --session <id>` reinicia no lugar o harness do agente da sessão,
sem mover nem reconstruir a cópia de trabalho dela.

O `mj purge-untracked` reescreve pontos de controle legados (anteriores ao
formato origin-delta) de sessões paradas para substituir o conteúdo armazenado
de arquivos não rastreados por arquivos vazios, mantendo intactos o histórico
Git rastreado e o estado da transcrição. Selecione uma sessão com
`--session <id>` ou todas as sessões paradas com `--all`; passe `--dry-run`
para estimar os bytes recuperados em disco sem modificar os arquivos. As
sessões em execução, as que já usam o formato origin-delta ou aquelas cujo
arquivo é referenciado por um estado de recuperação durável são ignoradas e
informadas.

O `mj review start` revisa, com o revisor da sessão, o turno que a sessão
acabou de terminar, como o `/review` faz no Prompt. Ele responde assim que a
revisão é aberta, o que pode levar alguns minutos enquanto um revisor é
escolhido e iniciado, e falha com o motivo quando a sessão ainda está
trabalhando, tem prompts na fila, é um subagente ou não tem nenhum revisor
utilizável. O `mj review status` exibe o status da revisão aberta, o papel do
revisor e o veredito, ou `no review is open`. O `mj review show` exibe a saída
por revisor de uma revisão concluída, incluindo o perfil, o modelo, o esforço,
o relatório completo, o veredito e o uso de cada revisor. Ele continua
funcionando depois que as sessões dos revisores são destruídas, o que acontece
quando o papel delas termina. Sem `--review`, ele mostra a revisão concluída
mais recente; passe o id de revisão que uma mensagem de veredito indica para
ler uma anterior. O prompt da conversa continua disponível enquanto a revisão é
executada. Consulte [Revisão de código](/pt-br/turn-review/).

O `mj destroy` remove permanentemente o registro da sessão ativa, o ambiente e
o arquivo de recuperação. A conversa é indexada primeiro no índice de
histórico: `mj sessions --session <id>` consegue encontrar a conversa
arquivada, e `mj resume --history <id>` inicia uma nova sessão a partir dela.
Isso restaura o contexto da conversa, não a cópia de trabalho excluída nem os
arquivos não exportados.
Os novos clones gerenciados não têm nenhuma branch no repositório de origem. O `mj close` foi removido: use `mj suspend` para manter a sessão, ou `mj destroy` para
removê-la (isso substitui `mj close --force`). O `mj cancel-turn` também foi
removido; use `mj interrupt-turn`. Os dois nomes antigos falham com um aviso
que indica o substituto e não executam nenhuma ação de ciclo de vida.

O `mj export` grava um patch ou um bundle em `--out`, ou na saída padrão quando
nenhum arquivo é indicado. As exportações de patch incluem todas as alterações
rastreadas. Use `mj fetch` para ler os arquivos não rastreados.
`--kind branch`, em vez disso, faz push do trabalho da sessão e informa a
branch e o remoto. Com `--json` e `--out`, o `mj export` exibe um objeto com o
`path`, os `bytes` gravados e o `format` (`patch` ou `bundle`); com `--json` e
sem `--out`, a própria exportação continua sendo a saída.

O `mj fetch` lê um caminho no destino de uma sessão, que pode ser outro host ou
um contêiner, para que uma sessão possa ler as evidências que outra sessão
cita. Um `--path` relativo é resolvido no diretório em que o agente da sessão é
executado; um absoluto é lido como o destino o escreve. Depois que os links
simbólicos são resolvidos, o caminho precisa estar no espaço de trabalho da
sessão, nos diretórios de relatórios dos subagentes dela ou no diretório
temporário do destino. Um arquivo é copiado como está. Um diretório chega como
um arquivo zip; os links simbólicos dentro dele são armazenados como links, não
seguidos. O fetch não impõe nenhum limite de tamanho. A
cópia vai para `$TMPDIR/mjolnir/<session>/` seguido do caminho no destino, com
`.zip` depois do nome de um diretório, e o `mj fetch` exibe esse caminho local.
Por exemplo, `mj fetch --session d8443f17… --path /tmp/rust-veto-cf` exibe
`/tmp/mjolnir/d8443f17…/tmp/rust-veto-cf.zip`. Com `--json`, ele exibe o `path`
local, o `kind` (`file` ou `directory`), o caminho `source` no destino e os
`bytes` gravados. `--stdout`, em vez disso, grava o arquivo, ou o arquivo zip,
na saída padrão. Os conteúdos de arquivos e de arquivos compactados passam por
arquivos temporários e blocos de E/S, em vez de buffers de memória com o
conteúdo inteiro. Se o daemon reiniciar durante um download, a CLI se reconecta
e tenta novamente de forma automática; um download parcial nunca é publicado
nem gravado no stdout.

`mj fetch --ls` lista o caminho na saída padrão em vez de copiá-lo: as entradas
de um diretório em ordem de nome, ou o próprio arquivo. Cada linha dá o tamanho
em bytes (`-` para um diretório), a hora de modificação em UTC e o nome, com
`/` depois de um diretório e `-> target` depois de um link simbólico. Os links
simbólicos são listados, não seguidos. Com `--json`, ele exibe o `path`
resolvido e um array `entries`; cada entrada tem `name`, `kind` (`file`,
`directory`, `symlink` ou `other`), `size`, `modified` (RFC 3339, ou null
quando o destino não registra nenhum) e `target` para um link simbólico. O
`mj transcript` pagina por `--after-seq`; use o `next_after_seq` da resposta
para a próxima página. Os papéis selecionados são filtrados antes do limite da
página. O cursor avança por entradas fora dessa seleção, portanto uma página
sem nenhum item correspondente ainda pode progredir. `latest_seq` é a sequência
mais recente da transcrição completa. `--limit` define um número-alvo de itens
correspondentes por página; as entradas empatadas com a mesma sequência ficam
juntas, portanto uma página pode exceder o alvo.

Com `--finished-only`, `next_after_seq` é um cursor de retomada exclusivo para
o prefixo de mensagens do agente terminadas: ele nunca ultrapassa a sequência
da mensagem do agente aberta mais antiga no momento. Se a página chegar a essa
mensagem aberta, o cursor para na sequência anterior; consulte novamente com
exatamente esse cursor, e a mensagem é retornada depois que o corpo dela
informar `streaming: false`. Se o limite da página for atingido primeiro, o
cursor é a última sequência retornada. Sem nenhuma mensagem do agente aberta
restante, ele pode avançar por linhas que não são do agente até `latest_seq`,
mesmo quando a página não tem itens. Aqui, "terminada" significa que o fluxo
armazenado estava fechado no momento da leitura. O ACP ainda pode acrescentar
blocos tardios ao mesmo `stable_id`; um consumidor que elimina duplicatas
apenas por `stable_id` pode ignorar essa revisão posterior.

Cada comando desta seção, exceto `mj events` e `mj respond`, aceita `--json`
para exibir o resultado em JSON. No `mj transcript`, o servidor aplica a
seleção de papéis padrão ou a seleção repetida de `--role` antes da paginação e
retorna `next_after_seq` e `latest_seq` com a resposta. `--finished-only`
filtra as mensagens do agente e usa o cursor de prefixo terminado descrito
acima. O `mj events` sempre exibe linhas JSON.
`mj login`, `mj go` e os comandos
`mj daemon` não aceitam `--json`. Os comandos desta seção são clientes da
[API HTTP](/pt-br/api-reference/), que documenta as rotas, os resultados de
espera, as pré-condições de exportação e o token bearer que esses comandos
leem. O `mj api-info` exibe o URL base; o `mj api-token` exibe o token bearer.

`mj new --workspace-id` seleciona um espaço de trabalho existente pelo ID; `--workspace` seleciona pelo nome. `--project-directory` seleciona o caminho do projeto, `--title`, `--model` e `--effort` definem as escolhas iniciais da sessão, e `--prompt-file` lê o prompt inicial de um arquivo. `--json` exibe o resultado em JSON. `--no-github-credentials` retém as credenciais, sem entregá-las à sessão nem aos filhos dela. `--orchestrators` ativa os orquestradores para os subagentes do Mjolnir em sessões novas ou movidas.

O `mj event` coloca na fila um evento externo de caixa de correio com uma chave de idempotência opcional; `--wake` inicia um turno se a sessão estiver ociosa. `clear-queue` cancela os prompts na fila, e `notices` lê os avisos de limpeza guardados, inclusive depois da destruição. `suspend --history-only` salva o histórico para uma nova cópia de trabalho; `--fix-blockers` resolve os bloqueios Git elegíveis. `--without-checkpoint` pula um novo ponto de controle, com `--yes` confirmando quando não existe nenhum ponto de controle verificado. `--dry-run` inspeciona as perdas sem fazer alterações, e `--json` emite o resultado.

Consulte [notificações](/pt-br/notifications/), [uso e cota](/pt-br/usage-and-quota/) e [GitHub Watch](/pt-br/github-watch/).

## Variáveis de ambiente do operador

A maior parte do comportamento pertence à [configuração](/pt-br/configuration/). Estas variáveis de ambiente selecionam locais no sistema de arquivos ou binários auxiliares antes que a configuração seja carregada:

| Variável | Finalidade |
| --- | --- |
| `MJ_CONFIG_DIR` | Diretório que contém `config.toml`; substitui o diretório de configuração da plataforma. |
| `MJ_DATA_DIR` | Raiz do banco de dados, dos logs, dos arquivos de recuperação e de outros estados locais do Mjolnir. |
| `MJ_WORKER_BINARY` | Binário de worker explícito compatível com o destino. |
| `MJ_WORKER_DIR` | Diretório em que os binários de worker incluídos são procurados. |
| `MJ_WORKER_URL` | URL alternativo de um worker remoto; pode conter `{target}` e exige `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Digest hexadecimal de 64 caracteres, obrigatório quando `MJ_WORKER_URL` está definida. |
| `MJ_VOICE_WORKER` | Executável explícito do voice-worker local. |
| `CODEX_HOME` | Diretório home do Codex usado pela descoberta na configuração e pela importação nativa. |
| `CLAUDE_CONFIG_DIR` | Diretório home do Claude Code usado pela descoberta na configuração e pela importação nativa. |
| `KIMI_CODE_HOME` | Diretório home do Kimi Code usado pela descoberta na configuração e pela importação nativa. |
| `GROK_HOME` | Diretório home do Grok Build usado pela descoberta na configuração e pela importação nativa. |
| `DSH_ACP_DATA_DIR` | Diretório home do perfil DSH usado pela descoberta na configuração e pelas sessões; o estado nativo do DSH fica no subdiretório `dsh-home/` dele. |
| `DEEPSEEK_API_KEY` | Chave de API do DSH, passada às sessões DSH quando as próprias credenciais do DSH não têm nenhuma. Ela tem prioridade sobre o `environment` do perfil. |
| `XDG_CONFIG_HOME`, `XDG_DATA_HOME` | Raízes da configuração do Muse e do armazenamento externo de sessões nativas, respectivamente. |
| `GH_TOKEN` / `GITHUB_TOKEN` | Token do GitHub disponível para sincronização com todos os destinos ativos, exceto um ambiente de execução bare nesta máquina. |
| `SLOPCOP_TOKEN` / `SLOPCOP_SERVICE` | Login do slopcop sincronizado com todos os destinos ativos, exceto um ambiente de execução bare nesta máquina. Elas têm prioridade sobre o login que o `slopcop login` armazenou, como acontece no próprio slopcop. |
| `GIT_SSH_COMMAND` | Comando SSH para o Git que o daemon executa para alcançar um remoto: o cache de clones (neste computador ou na máquina SSH que o guarda), as verificações de base dos pontos de controle, as verificações de árvores de trabalho gerenciadas e de publicação neste computador e a leitura da origem por um Move. Sem ela, esses usos recorrem a um comando não interativo que confia em uma nova chave de host no primeiro uso. O Git executado em um destino segue as próprias configurações SSH desse destino. |
| `RUST_LOG` | Filtro de log do controlador. |

Definir `MJ_WORKER_URL` exige `MJ_WORKER_SHA256`; um worker baixado sem verificação não é aceito. Um digest definido sem URL é ignorado.

Execute `mj <command> --help` para ver a grafia exata da versão instalada e o resumo das opções. Continue em [solução de problemas](/pt-br/troubleshooting/) para os logs, o diagnóstico de destinos e as falhas comuns de comandos.
