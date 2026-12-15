---
title: Ciclo de vida das sessões
description: Criar, enfileirar, desconectar, salvar pontos de controle, parar, retomar, importar e recuperar sessões do Mjolnir.
sourceHash: "2140ff9eafd1"
---

Uma sessão do Mjolnir é uma conversa durável mais o destino em que o harness de código dela é executado. O dashboard pode ir e vir: o worker do lado do destino é dono da fila durável de prompts e do diário de eventos, enquanto o daemon de cada usuário é dono da conexão, da orquestração do ciclo de vida e dos pontos de controle, além de uma projeção local desse estado.

## Símbolos de status das sessões

Cada linha de sessão no terminal começa com um símbolo de status fixo. Os símbolos continuam visíveis em projetos recolhidos, listas de sessões minimizadas, barras laterais estreitas e prévias de espaços de trabalho.

| Símbolo | Status |
| --- | --- |
| `◐` | Trabalhando, incluindo revisões e comandos em segundo plano |
| `!` | Esperando sua resposta ou uma decisão de revisão |
| `✓` | Ociosa com atividade não lida, ou uma revisão limpa concluída |
| `○` | Ociosa sem atividade não lida, incluindo um subagente em repouso (a linha dele mostra "Em repouso") |
| `·` | Atividade ainda indisponível |
| `?` | Desconectada ou inacessível |
| `×` | Falhou ou foi perdida |
| `↑` | Iniciando |
| `↻` | Sendo retomada |
| `⇄` | Sendo movida |
| `▣` | Salvando um ponto de controle |
| `↓` | Sendo suspensa, ou um subagente parando porque a sessão principal está sendo suspensa |
| `■` | Suspensa |
| `⊗` | Sendo destruída |

Uma falha tem precedência sobre um worker inacessível, que tem precedência sobre um pedido de resposta, que tem precedência sobre atividade não lida. Ler uma sessão concluída troca a marca de verificação dela pelo círculo de ociosa.

Com o conjunto de símbolos ASCII (**Configurações → Avançado → Símbolos**, ou
automaticamente em um terminal sem UTF-8), os mesmos estados são mostrados como
`*` trabalhando, `!` esperando, `+` não lida, `-` ociosa, `.` desconhecido, `?`
inacessível, `x` falhou, `^` iniciando, `~` sendo retomada, `<>` sendo movida,
`#` salvando um ponto de controle, `v` sendo suspensa, `=` suspensa e `X` sendo
destruída.

Para os controles e a entrega de notificações, consulte [Notificações](/pt-br/notifications/).

## Precisa de atenção

Uma sessão precisa de atenção quando está esperando por você em vez de trabalhar. Há quatro motivos, do mais urgente para o menos urgente:

1. `×` **Com falha**: a sessão, a última parada ou movimentação dela ou a revisão dela falhou.
2. `?` **Inacessível**: não é possível alcançar o worker, portanto nada do que é mostrado sobre a sessão está atualizado.
3. `!` **Aguarda resposta**: o agente fez uma pergunta, ou uma revisão produziu achados a responder.
4. `✓` **Não lida**: o turno terminou e ninguém leu o que ele disse.

Uma sessão que está trabalhando, iniciando, sendo suspensa ou que já foi lida não precisa de atenção.

Cada aba de espaço de trabalho traz o símbolo mais urgente entre as próprias sessões e quantas delas estão sinalizadas, como em `Default !2`. Uma aba sem nada sinalizado não traz nenhum indicador. Um título de projeto recolhido e um painel Sessões minimizado trazem o mesmo indicador.

`prefix+o` abre a próxima sessão que precisa de você, nessa ordem, e troca de espaço de trabalho quando a próxima está em outra aba. `prefix+a` marca todas as sessões como lidas, o que limpa apenas o motivo `✓`; perguntas, falhas e sessões inacessíveis continuam sinalizadas. Consulte [Sessões que precisam de você](/pt-br/terminal-surface/#sessões-que-precisam-de-você).

Uma sessão parada cuja falha precisa de você permanece em Sessões até que você a retome, dispense a notificação ou a destrua. `prefix+o` seleciona a linha dela. Enter a retoma, e `.` abre as ações dela, que incluem **Dispensar a notificação** e **Destruir a sessão**.

## Criar uma sessão

Pressione **Criar**, `n`, `N` ou `prefix+c` em qualquer lugar do dashboard no
terminal. O assistente completo resolve quatro coisas:

1. Um [perfil](/pt-br/profiles/) seleciona Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH ou Antigravity e as credenciais a usar.
2. Um [destino](/pt-br/targets/) seleciona o ambiente local, de contêiner, SSH ou EC2.
3. Uma origem de projeto fornece o diretório de trabalho: um [bundle](/pt-br/workspaces-bundles/) para um destino gerenciado ou um diretório existente para um destino bare. Um diretório bare local não precisa ser uma cópia de trabalho Git; um diretório bare via SSH precisa.
4. Uma revisão final antes da inicialização, com diretórios anexados opcionais e dimensionamento do contêiner por sessão quando o destino oferece suporte a isso.

Quando há apenas um destino disponível e ele não tem tamanho a definir, o
assistente escolhe esse destino e pula a etapa de destino. Por exemplo, em um
host sem Podman nem Docker, `localhost` é o único destino. A numeração passa
então a contar três etapas, e a revisão continua mostrando o destino. Um destino
de contêiner ou EC2 mantém a etapa dele mesmo quando é o único, porque é nela que
você define o tamanho.

**Criar uma cópia de trabalho isolada**, na revisão final, controla se uma
sessão Git bare recebe uma cópia de trabalho separada ou usa diretamente o
diretório selecionado. A opção vem marcada por padrão para cópias de trabalho
principais e desmarcada para árvores de trabalho vinculadas. Contêineres, VMs e
diretórios simples a deixam desativada. As revisões no terminal e na web
oferecem essa escolha. Abrir um espaço de trabalho vazio não cria uma sessão.

O provisionamento é executado em segundo plano. A nova linha aparece imediatamente em Sessões, o status dela muda à medida que cada etapa da inicialização termina, e uma falha continua visível com diagnósticos úteis. `prefix+shift+c` cancela uma inicialização em andamento sem bloquear o restante do dashboard.

As escolhas de CPU, memória e diretórios anexados de cada sessão ficam no banco de dados de estado do Mjolnir, e não em `config.toml`. As configurações do contêiner usam a mesma alocação que Nova sessão, Retomar e Mover: CPUs inteiras e memória em GiB. Salvar valida o tamanho; a admissão no host é feita quando o próximo contêiner é criado. Até lá, um contêiner em execução continua contando com o tamanho aplicado. As edições do contêiner feitas depois pela paleta de comandos (`prefix+:`) → **Configurações do contêiner** entram em vigor na próxima vez que esse contêiner for criado.

## Trabalhar, enfileirar e cancelar

Digite no Prompt e pressione `Enter`. Se o harness já estiver respondendo, outro prompt enviado entra na fila durável dessa sessão. A fila continua em ordem mesmo depois que todos os clientes de terminal e de navegador se desconectam.

A área de prompt também entende:

- `!command` para executar `bash -lc` de forma independente dentro do espaço de trabalho da sessão.
- `/config` para abrir uma caixa de diálogo de configurações que lista as
  configurações ajustáveis pelo usuário que o harness ativo anuncia. A política
  de permissões do destino controla as configurações de permissão; use `/plan` e `/implement` para entrar no modo Plan ou sair dele. `/config <key>` abre os valores dessa configuração, enquanto
  `/config <key> <value>` aplica um diretamente. Uma alteração enviada durante um
  turno entra na fila com o restante do trabalho.
- `/model` e `/effort` para alterar as configurações do harness. Uma alteração enviada durante um turno entra na fila com o restante do trabalho.
- `/fast`, `/plan` e `/implement` quando o harness ativo expõe o modo correspondente.
- `/review` para uma revisão antes do push do trabalho com commit; consulte [Revisão de código](/pt-br/turn-review/).
- Os comandos de barra anunciados pelo agente, que aparecem no preenchimento automático ao lado dos comandos locais do Mjolnir.

Pressione `Esc` para cancelar o turno ativo do agente ou o comando de shell. Isso não para o worker, não exclui os prompts na fila nem desconecta o cliente. Um prompt que ainda espera para entrar no turno em execução continua na fila e é executado em seguida, portanto `Esc` também é a forma de parar de esperar por uma chamada de ferramenta longa. Use `prefix+shift+c` apenas para uma operação de ciclo de vida, como inicialização, retomada ou parada.

### Quando um turno fica inativo

Um turno normalmente termina quando o harness responde. Se o processo da ponte do harness for encerrado, se a conexão dele for fechada ou se o worker reiniciar, o Mjolnir informa um turno com falha em segundos, com o motivo em `mj wait` e na transcrição. Limites opcionais de travamento e a classificação de turnos ativada por chave também podem encerrar o turno acompanhado pelo Mjolnir, como descrito abaixo.

O silêncio é diferente. Um turno pode não enviar absolutamente nada por muito tempo e estar perfeitamente saudável, porque uma compilação de vinte minutos não produz tráfego de protocolo. A menos que o classificador de turnos identifique com confiança um pedido de resposta sua, o Mjolnir informa o silêncio e deixa a decisão para você. Depois que um turno em execução fica inativo por um minuto, `mj sessions --session <id>` exibe `running, no harness activity for about N minutes`, `mj wait` diz o mesmo na mensagem de tempo esgotado, e a linha da sessão nas interfaces de terminal e web mostra um relógio `Quiet` ao lado dos relógios do turno e da etapa. Se você decidir que o turno não vai voltar, encerre-o com `mj interrupt-turn` ou `Esc`.

Um adaptador pode, ocasionalmente, escrever a mensagem final e fazer o commit, mas depois não enviar a resposta que fecha o turno. Depois de um longo silêncio, quando nada mais está em execução e a última resposta parece um relatório de devolução, o classificador Jev (veja abaixo) pode encerrar o turno acompanhado. A conexão com o harness continua aberta, então uma resposta atrasada ainda pode aparecer na transcrição. A opção `MJ_TURN_STALL_TIMEOUT_MS` faz um turno falhar com o motivo `harness_inactive` depois do silêncio configurado. Ela fica desativada por padrão porque também encerra turnos saudáveis que estão apenas lentos.

O Mjolnir pede ao **Jev**, um classificador hospedado, que leia algumas coisas difíceis de saber apenas pelo harness: se o agente está esperando por você, se ele está parando, se ele fez a mesma pergunta de novo enquanto você está ausente e se um processo em segundo plano ainda importa. O Jev é o classificador GLiDE da Fastino, acessado por meio de um proxy mantido pela Brokk, e não precisa de nenhuma chave sua. Ele recebe o texto recente da conversa, por isso pode ser desligado: desmarque **Configurações → Privacidade → Jev (serviço hospedado)** ou defina `enabled = false` em `[jev]` no `config.toml`. Consulte [O que sai desta máquina](/pt-br/security/#o-que-sai-desta-máquina-por-padrão).

Quando o Jev tem confiança de que um turno em execução está esperando por você, a sessão é marcada como em espera (`mj wait` retorna `input_required`), mesmo que o harness ainda possa estar em execução. Quando uma resposta concluída deixa tarefas em segundo plano listadas, o Jev decide se o agente está ocioso ou se espera continuar. Baixa confiança, limites de taxa e solicitações com falha não mudam nada: a sessão mantém o status normal, e as solicitações com falha são tentadas novamente depois de um minuto, com espera crescente até cinco.

O Jev também ajuda a decidir quando uma sessão está inativa, ou seja, quando o worker dela pode ser substituído por um upgrade, ter um ponto de controle salvo ou ser movido sem perder nada. Um turno, uma chamada de ferramenta, uma mensagem na fila ou um objetivo ativo sempre mantêm uma sessão ocupada. Quando a única coisa que resta é um comando em segundo plano, como um observador ocioso ou um servidor deixado no ar para depois, um "ninguém precisa disto" confiante permite que a sessão conte como inativa, e o processo para junto com o worker. Sem uma resposta confiante, qualquer trabalho restante em segundo plano mantém a sessão ocupada. Os seus próprios shells nunca são avaliados dessa forma.

Cada solicitação ao Jev também é registrada em `jev-decisions/`, no diretório de dados do daemon e na raiz de cada worker (quatro arquivos rotativos de 8 MiB por dono), para que você possa ver o que foi enviado e o que o Mjolnir fez com a resposta. Esses arquivos contêm texto das conversas, e as entradas antigas expiram com a rotação. Quando o Jev identifica um turno em execução como esperando uma resposta, a transcrição mostra: **Classificador: o agente parece estar esperando por você. O harness ainda pode estar em execução.** Quando ele encerra um turno parado, o aviso diz que o agente parecia estar concluindo e que o harness ainda pode estar em execução.

## Como funcionam os subagentes do Mjolnir

Com a delegação do Mjolnir ativada, uma sessão principal usa `spawn_worker` do
`mj-agents` para iniciar um filho. Quando os dois tipos de tarefa estão
configurados, `straightforward` serve para trabalho delimitado com um caminho
claro e `subtle` para trabalho que exige mais discernimento; com apenas Simples
configurado, a ferramenta não tem argumento de tipo de tarefa.
`spawn_worker` retorna um ID de filho e `report_dir`; `list_agents` mostra o
status, incluindo as falhas de inicialização. Um filho encerra a tarefa com um
relatório de devolução; evidências mais longas ficam no diretório de relatórios
dele. Use `fetch` para listar ou copiar arquivos e diretórios do destino de um
filho, e `close` quando o filho não for mais necessário.

`send_message` pode entregar a um destinatário ocupado no próximo limite de
ferramenta nos harness compatíveis; caso contrário, coloca um turno na fila. Ele
acorda os destinatários ociosos e reinicia os filhos em repouso. O Codex que
usa a API da DeepSeek recebe as mensagens depois do turno atual. Claude Code,
Codex, DSH, OpenCode e Antigravity oferecem suporte às ferramentas de delegação
do Mjolnir; as ferramentas disponíveis dependem do papel e da configuração da
sessão. Consulte [Perfis](/pt-br/profiles/) para a configuração.

## Ações da sessão

O botão **⋯** em uma linha de sessão, `.` no painel Sessões e `prefix+.`
abrem o menu de ações da sessão. O menu agrupa as ações sob divisórias:

- **Conteúdo**: **Arquivos alterados** lista os arquivos que a cópia de trabalho
  da sessão alterou, com a branch e a distância dela em relação ao upstream.
- **Organizar**: **Renomear…**, **Fixar…** e **Desafixar**.
- **Ciclo de vida**: **Configurações do contêiner** (somente sessões em
  contêiner), **Mover…**, **Suspender…** e **Reiniciar**.
- Depois de uma divisória simples: **Destruir…**.

Um botão **Copiar o ID da sessão** fica no canto superior direito do menu.

O menu omite as ações que não se aplicam à sessão. Uma ação que se aplica, mas
ainda não pode ser executada, continua no menu, esmaecida, com o motivo.

**Copiar o ID da sessão** coloca o ID completo da sessão na área de
transferência, para comandos como `mj wait --session <id>`. O rodapé confirma a
cópia com os oito primeiros caracteres do ID.

Clicar com o botão direito em uma linha de sessão no terminal abre um pequeno
menu no ponteiro, para a sessão dessa linha e sem mover a seleção:

- **Dispensar a notificação**, esmaecido enquanto a sessão não tem nada a dispensar.
- **Copiar o ID da sessão**, a mesma cópia descrita acima.
- **Nova sessão com estas configurações** inicia na hora uma nova sessão de
  nível superior, sem caixa de diálogo, usando o perfil, o ambiente de execução,
  o espaço de trabalho, o projeto, os diretórios anexados, a delegação e a
  substituição de modelo do oráculo, a configuração de revisão, as recusas do
  GitHub e da memória do projeto e o tamanho do contêiner da sessão. Ela deixa para trás o
  título, a conversa, o vínculo com a sessão principal e qualquer árvore de trabalho
  gerenciada, para a qual pede uma nova. Um modelo ou esforço escolhido dentro da
  sessão não é copiado; o perfil os fornece. Se o perfil ou o espaço de trabalho
  não puder mais ser usado, a nova sessão usa outro, e o rodapé informa isso. Se
  o ambiente de execução ou o projeto não puder mais ser usado, o assistente de
  nova sessão é aberto em vez disso.

Clicar com o botão direito em uma aba de espaço de trabalho abre **Limpar as
notificações** no ponteiro. Essa ação dispensa todas as notificações que podem
ser dispensadas nesse espaço de trabalho, incluindo as sessões de subagentes; o
item fica desativado quando não há nada a dispensar. Erros e formulários não
têm nada a dispensar e continuam sinalizados, e a barra de avisos informa
qualquer dispensa que o daemon recuse.

## Desconectar e reconectar

`prefix+q` desconecta o cliente de terminal atual. Os turnos ativos, os comandos de shell e os prompts na fila continuam em execução sob o daemon.

Execute `mj` novamente para reconectar. O Mjolnir seleciona o espaço de trabalho e abre a sessão cujo agente falou por último. Você também pode se reconectar pelo [visualizador web](/pt-br/web-viewer/) autenticado.

Enquanto o terminal mostra **Abrindo a sessão**, `Esc` cancela essa conexão,
selecionar outra sessão troca imediatamente, e `prefix+q` continua encerrando.
A abertura expira depois de 15 segundos. Uma abertura com falha ou cancelada
continua suspensa; pressione `Enter` na sessão em Sessões para tentar novamente.
Cancelar a conexão deixa o agente em execução.

Uma sessão cujo destino falhou nunca é aberta sozinha: a escolha da
inicialização a pula, e selecioná-la mostra uma faixa **Sessão com falha** com o
erro registrado, em vez de uma conexão que não consegue terminar. `Enter` nela
pergunta se você quer ler a transcrição ou recuperá-la, e **Excluir a sessão** a
remove. Um aviso do daemon sobre uma sessão em outro espaço de trabalho começa
com o nome desse espaço de trabalho, e **Mensagens recentes** da paleta guarda o
texto inteiro de cada aviso, com quebra de linha, para que uma falha longa
continue legível depois que o rodapé a cortou.

Os salvamentos de rascunhos são executados em segundo plano. Se o daemon não
confirmar um salvamento em 15 segundos, o Mjolnir informa a incerteza e permite
sair. Um aviso de salvamento de rascunho não confirmado continua visível depois
que o terminal é fechado; reconecte para verificar o estado salvo.

Parar o daemon é diferente de desconectar:

```sh
mj daemon stop
```

O daemon é encerrado de forma controlada, mas os workers desconectados continuam em execução. Iniciar `mj` novamente reconecta o controlador.

## Pontos de controle

As sessões em execução publicam pontos de controle ao vivo incrementais no armazenamento local `session-mirrors/` do daemon na conexão do worker, no fim de um turno, em alterações de referência ou commit do Git, no aviso de interrupção do EC2 Spot e na suspensão explícita. O trabalho posterior ao último espelho publicado ainda pode ser perdido se o destino desaparecer. A suspensão salva um ponto de controle verificado antes de liberar o ambiente. Os pontos de controle guardam o estado do Git: branches, tags, stashes, commits, alterações preparadas e não preparadas em arquivos rastreados e árvores de trabalho vinculadas dentro da cópia. Arquivos não rastreados são perdidos, a menos que passem por `git add` antes. Os arquivos ignorados pelo Git nunca são mantidos.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contém arquivos temporários grandes, evidências e recibos. Ele é excluído do Git e dos espelhos de pontos de controle do daemon. Mover para outra máquina o transfere diretamente; Suspender o descarta após a confirmação de descarte do keep.

Em destinos EC2 Spot, `.mj/keep` é sincronizado com o S3 por padrão; em outros destinos EC2, ative com `keep_s3 = true` (a configuração do destino EC2; Automático a ativa no Spot) ou `mj ec2 create --keep-s3`. O bucket padrão, `mj-keep-<account-id>-<region>`, é criado quando necessário com acesso público bloqueado, criptografia AES-256 padrão, versionamento desativado e uma regra para cancelar uploads multipart incompletos após um dia. Altere-o com `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` ou `--keep-bucket off` para desativar a sincronização, inclusive no Spot.

O daemon assina previamente URLs de curta duração com suas credenciais AWS e as envia pelo relay SSH; não é necessária uma função do IAM para a instância. O worker envia os arquivos alterados diretamente ao S3 na conexão, no fim de um turno, em alterações de referência ou commit do Git e em avisos de interrupção Spot, usando uploads multipart acima de 16 MiB; o daemon conclui esses uploads e exclui as chaves removidas. Após a perda do host EC2, a substituição automática ou `mj resume` em qualquer destino baixa os arquivos salvos e verifica seu SHA-256 antes de iniciar o worker. Uma falha no download ou na verificação interrompe Retomar antes do início do worker, impedindo que um diretório vazio sobrescreva o S3. A barreira após a perda do Spot preserva o prefixo; Suspender ou Destruir intencionalmente, ou Mover para um destino sem a mesma configuração de keep no S3, exclui o prefixo da sessão e os uploads multipart incompletos.

O Mjolnir verifica o arquivo byte a byte com o SHA-256 do destino e verifica o manifesto interno e os hashes do conteúdo dele antes de usá-lo. As credenciais e os tokens ativos do GitHub não são gravados nos pontos de controle.

## Suspender com segurança

Selecione uma sessão ativa, pressione `prefix+:` e escolha **Suspender a sessão**. Suspender uma sessão:

1. Congela o despacho em um limite seguro.
2. Captura e verifica um arquivo de recuperação atual.
3. Para os subagentes do Mjolnir dela, se houver algum (veja abaixo).
4. Encerra o grupo de processos dono ou o worker remoto.
5. Descarta o clone gerenciado, o contêiner ou a instância da sessão somente depois que o worker parou.
6. Deixa o registro da sessão e o arquivo verificado disponíveis para retomar.

Se a criação ou a verificação do ponto de controle falhar, a suspensão se recusa
a remover o ambiente e informa a falha. A sessão e os subagentes dela continuam
em execução. Tente suspender novamente depois de resolver o problema. Quando o
próprio ponto de controle não puder ser concluído (por exemplo, porque o destino
ou o repositório está danificado), escolha **Suspender sem ponto de controle…**
(`mj suspend --without-checkpoint`). A confirmação mostra a idade do ponto de
controle anterior ao qual Retomar vai voltar — ou avisa quando não existe nenhum
ponto de controle anterior, caso em que a sessão não pode ser retomada. Parar sem
um ponto de controle libera o ambiente na base do melhor esforço e informa como
avisos os recursos inacessíveis.

### Subagentes em repouso

Um subagente é executado no destino da sessão principal dele. Em um contêiner, cada
subagente ativo ocupa centenas de processos e threads do limite de processos do
contêiner, mesmo quando está apenas esperando. Por isso, quando o turno de um
subagente termina e a sessão principal foi avisada, o Mjolnir o coloca em repouso:

- O worker e o harness dele param, de modo que ele não ocupa nenhum processo de
  harness. Colocá-lo em repouso para o harness e os processos abaixo dele; um processo que
  o agente iniciou desanexado, por exemplo com `setsid`, não faz parte dessa
  árvore e pode continuar em execução. Por isso, quando o turno de um subagente
  termina, o worker dele observa quais processos consegue encontrar na árvore de
  processos do worker ou com o marcador desta sessão, e o que a árvore de
  trabalho contém, antes de publicar o resultado do turno. Os dois são lidos
  juntos, e os fatos fazem parte do registro do resultado, de modo que o
  relatório que a sessão principal recebe os lista como observação do Mjolnir, antes do
  texto do próprio filho, e nada espera por eles depois. Um processo fora desse
  escopo, como um job iniciado com `env -i setsid` cujo shell de origem já foi
  encerrado, não é visto. Não há limite de tempo para a observação: o próximo
  turno do subagente começa depois dela. Ela só termina antes se o harness parar
  ou for encerrado, e o resultado então diz que os fatos estão indisponíveis e
  por quê. Um turno registrado por um worker mais antigo não tem fatos, e o
  relatório diz isso. `list_agents` mostra as mesmas linhas em
  `facts`.
- A conversa, o relatório e os arquivos dele no destino permanecem. A linha dele
  mostra o símbolo de ociosa e diz "Em repouso". A mensagem de relatório que a
  sessão principal recebe e `list_agents` o mostram como concluído, com
  `"parked": true`.
- O Mjolnir só coloca um subagente em repouso quando não há nada na fila para ele. Um
  subagente que o Mjolnir lembrou de entregar o relatório é colocado em repouso depois
  que o turno do lembrete termina.
- Quando a sessão principal envia uma mensagem a ele com `send_message`, o Mjolnir o inicia de novo
  no lugar, espera até que o harness dele tenha carregado a conversa e então
  entrega a mensagem. Isso pode levar dezenas de segundos. Se a inicialização
  falhar, o subagente continua em repouso, e a sessão principal é informada do que
  falhou para poder tentar novamente.
- Se a colocação em repouso falhar, o subagente continua ativo e a falha é registrada
  no log.

Uma sessão pode ter no máximo `max_concurrent` subagentes ativos (consulte
[Configuração dos subagentes](/pt-br/configuration/#subagentes-subagents)). Um
subagente conta enquanto ocupa processos, ocioso ou não; um subagente
em repouso, parado ou com falha não conta. Um `spawn`, ou um `send_message` que
iniciaria um subagente em repouso, é recusado acima do limite. A recusa lista os
subagentes ativos com o estado deles e diz que um subagente libera a vaga quando
entrega o relatório ou é fechado.

Quando um subagente não consegue iniciar porque o contêiner dele ficou sem vagas
de processos, a sessão principal é informada disso claramente, com `pids.current` e
`pids.max` do contêiner quando o Mjolnir consegue lê-los, e recebe o pedido de
fechar os subagentes de que não precisa mais.

Fechar um subagente em repouso não o inicia: ele termina da mesma forma que ao
fechar um subagente ocioso, e `list_agents` então o informa como `"stopped"`.

### Subagentes e suspensão

Uma sessão que usa os subagentes do Mjolnir recebe de volta o trabalho de cada
filho como o relatório que o filho entrega. Suspender a sessão suspende apenas
a própria sessão:

- Cada subagente ativo é parado e removido, sem uma cópia de recuperação
  própria. A conversa dele é adicionada primeiro ao índice de histórico, de modo
  que `mj sessions --session <child-id>` ainda a encontra.
- Enquanto um subagente para, a linha e a conversa dele dizem "Parando".
- Um subagente que já entregou o relatório, ou que está em repouso, é parado
  sem aviso, já que o relatório dele já chegou à sessão. Um subagente
  em repouso não é iniciado antes.
- Quando um subagente ainda não entregou o relatório, o Mjolnir informa isso:
  "2 subagentes não devolveram o controle; suspender os interrompe". O terminal e o
  visualizador web pedem confirmação antes quando conseguem ver um subagente
  ainda trabalhando; o terminal nomeia até três deles e depois conta o restante
  ("Os subagentes "Alpha", "Bravo", "Charlie" e mais 2 não devolveram o
  trabalho"). `mj suspend` exibe o aviso quando a suspensão é aceita, e a API o
  retorna na resposta.
- Os subagentes só param depois que a cópia de recuperação da sessão é
  verificada, de modo que uma suspensão que falha antes desse ponto os deixa em
  execução.
- Um subagente que não pode ser parado normalmente, por exemplo porque o destino
  dele está inacessível, é removido mesmo assim. Ele nunca faz a suspensão da
  sessão falhar.

Quando a sessão é retomada, uma linha na conversa dela lista os subagentes que a
suspensão parou, e o agente dela é informado no primeiro prompt: quais
subagentes foram parados, em que cada um estava trabalhando, se cada um tinha
entregado o relatório e que o trabalho não entregue foi perdido. O agente pode
iniciá-los de novo com `spawn` se ainda precisar desse trabalho. O agente é
informado uma única vez; se a sessão for suspensa de novo antes do próximo
prompt dela, ele não é informado outra vez. Se uma suspensão ou um descarte
falhar depois de ter parado subagentes e a sessão ainda estiver em execução, a
sessão é informada imediatamente da mesma forma, sem esperar por uma retomada.

**Destruir a sessão…** é uma ação irreversível separada, tanto na interface do
terminal quanto na web. Ela remove o ambiente, a cópia de trabalho gerenciada e
o arquivo de recuperação, portanto o trabalho que não recebeu push nem foi
exportado é perdido. A conversa é arquivada, e não excluída: `mj sessions --session <id>`
passa a listar a sessão como `archived`, e `mj resume --history <id>` inicia uma
nova sessão a partir da conversa dela (consulte
[Histórico de sessões](#histórico-de-sessões)).
Os novos clones gerenciados não têm branch
no repositório de origem; as branches deles só sobrevivem em um remoto publicado
ou no arquivo de recuperação. As árvores de trabalho vinculadas mais antigas
mantêm a branch gerenciada por padrão e oferecem a opção de excluí-la.

**Interromper o turno** deixa o ambiente disponível para outros prompts.
Nas sessões do Codex, interromper um turno para o agente, mas um comando de shell
que o turno estava executando pode continuar em execução até terminar sozinho. O
Codex não lista esse comando como uma tarefa em segundo plano, então
`mj stop-task` também não consegue pará-lo
([openai/codex#42717](https://github.com/openai/codex/issues/42717)).
**Fechar o painel** apenas fecha um visualizador; não interrompe nem suspende uma sessão.

## Retomar em um novo destino

`prefix+g` e o botão **Abrir** abrem a caixa de diálogo de sessões nas sessões
em execução. Pressione `→` uma vez para ir à aba **Suspensas**, que lista todas
as sessões do Mjolnir que não estão ativas, incluindo os registros que foram
arquivados antes por um provedor. Os metadados de arquivamento do provedor são
mostrados como somente leitura. Pressionar Enter em uma linha abre o assistente
de retomada, que permite:

- manter o perfil original ou escolher outro perfil de harness;
- escolher um destino compatível e ajustar os recursos dele (quando apenas um
  destino serve para a sessão e ele não tem tamanho a definir, o assistente o
  escolhe e pula essa etapa);
- revisar ou atualizar as origens dos repositórios se o histórico Git arquivado não existir mais na origem configurada;
- manter a fila de prompts pendentes ou descartá-la antes da inicialização.

Retomar provisiona um novo destino e restaura o arquivo verificado; não reativa no lugar um contêiner ou uma instância desatualizados. O assistente verifica a compatibilidade do destino antes do provisionamento.

Uma sessão de contêiner retomada é executada na imagem que o destino daria hoje a uma nova sessão do projeto dela: a imagem do projeto para essa plataforma, quando houver uma atribuída, senão a `image` do destino, senão a imagem de sessão padrão. Ela não mantém a imagem com que foi criada, mesmo no mesmo destino. As ferramentas de que um projeto precisa vêm da [receita](/pt-br/project-environments/) dele, que é executada de novo em qualquer imagem em que a sessão for parar; nada do que foi instalado manualmente dentro do contêiner antigo é levado.

A retomada entre harness é compatível. Quando o novo perfil usa outro harness, o Mjolnir condensa a transcrição canônica em um resumo de transição de tamanho limitado. O estado do repositório e a conversa visível sobrevivem, mas os detalhes de implementação privados do harness não se tornam histórico portátil.

### Retomar por um script

```text
mj resume --session <id> [--profile <id>] [--target <id>] [--queue start|discard]
mj wait --session <id>
```

`mj resume` executa a mesma operação que o assistente, sem ele. O próprio
registro da sessão fornece o perfil e o destino quando o comando não indica
nenhum, de modo que encerrar uma sessão depois da captura e continuá-la mais
tarde pode ser feito por script: `mj suspend --session <id>` e depois
`mj resume --session <id>` quando você a quiser de volta. O comando responde
assim que o daemon assume a sessão; `mj wait` fica bloqueado enquanto a retomada
é executada e informa o motivo se ela falhar. Depois disso,
`mj set-config`, `mj prompt` e `mj message` funcionam como em qualquer sessão ativa. A mesma
operação é `POST /api/v1/sessions/{id}/resume` na
[API HTTP](/pt-br/api-reference/#retomar-uma-sessão-suspensa).

Para testar a recuperação nativa de uma sessão selecionada, use **Reiniciar o
agente** na paleta de comandos do terminal ou suspenda e retome essa sessão com
os comandos acima. Isso para o worker dela e inicia um novo, que tenta recarregar
a sessão nativa registrada. Nas sessões em contêiner, **Reiniciar o agente**
sempre mantém o contêiner atual e
o sistema de arquivos dele, incluindo os arquivos do espaço de trabalho, os
caches e as ferramentas instaladas manualmente. Alterações nos padrões de imagem,
nos diretórios anexados ou no dimensionamento nunca transformam Reiniciar em uma
substituição do contêiner. Os diretórios anexados e o dimensionamento salvos se aplicam quando um novo
ambiente é criado explicitamente.

Escolha **Fazer upgrade do contêiner e reiniciar…** no menu da sessão ou a
alternativa na caixa de diálogo Reiniciar para selecionar uma imagem mais nova. A
confirmação mostra as duas imagens e explica que as montagens do espaço de
trabalho e do cache são reanexadas, enquanto o estado da camada gravável, como
pacotes instalados manualmente, pode ser perdido. Um ponto de controle não
preserva o ambiente inteiro. Um worker ocupado conclui o trabalho aceito antes
que o upgrade comece. Os upgrades pendentes sobrevivem à substituição do daemon
e podem ser cancelados antes que a substituição comece. Os layouts de
armazenamento não compatíveis falham antes de parar o worker. Consulte
[Contêineres](/pt-br/containers/) para o limite do que é preservado.

Reiniciar apenas o daemon do Mjolnir deixa
os workers desconectados em execução e não testa o recarregamento nativo. Se o
Codex ou o Claude informar que uma sessão nativa que nunca recebeu prompt está
ausente, o Mjolnir avisa e abre uma nova sessão nativa vazia com o mesmo ID de
sessão do Mjolnir. Uma sessão nativa com uso registrado não é substituída dessa
forma. Para atribuir workers durante o diagnóstico, os workers iniciados pelas
versões atuais do Mjolnir trazem o `MJ_INSTANCE` dono deles no ambiente do
processo; os workers iniciados antes da adição desse marcador o recebem depois
de uma reinicialização de sessão compatível.

### Retomar uma sessão local em um contêiner

Uma sessão que executa o agente em um diretório desta máquina pode ser retomada
em um destino isolado quando esse diretório é uma cópia de trabalho Git completa
com um remoto de rede. Escolher esse destino mostra o que a movimentação vai
fazer antes que qualquer coisa seja parada e pede que você confirme:

- qual remoto é clonado, em qual branch a sessão continua e para onde o
  `git push` vai;
- quantos commits ainda não estão no remoto, porque eles viajam dentro do
  ponto de controle;
- as alterações preparadas e não preparadas em arquivos rastreados, que viajam com esse estado do Git;
- que os arquivos não rastreados e os arquivos ignorados pelo Git não são mantidos;
- se a cópia de trabalho fica para trás nesta máquina.

O que viaja é o estado do Git da cópia de trabalho: commits que não estão em
nenhuma branch remota, alterações preparadas e não preparadas em arquivos
rastreados e árvores de trabalho vinculadas dentro da cópia de trabalho.
`$MJ_KEEP_DIR` viaja quando a sessão é movida para outra máquina; a suspensão
não o salva. Os arquivos não rastreados são perdidos, a menos que passem por
`git add` antes. Os arquivos ignorados pelo Git — saída de compilação, arquivos
`.env`, `node_modules` — nunca são mantidos, e tudo o que está fora da cópia de
trabalho fica para trás. As etapas de instalação e os arquivos em outros lugares
do host não são migrados. Uma movimentação no lugar mantém o ambiente, então
esses arquivos permanecem no disco.

A regra da branch acompanha a cópia de trabalho. Um clone gerenciado chega na
branch selecionada ou padrão dele. Uma sessão aberta diretamente na sua própria
cópia de trabalho chega na branch em que essa cópia de trabalho estava, e
`git push` dentro do contêiner faz push dessa branch. No segundo caso, a sua
cópia de trabalho fica nesta máquina e deixa de acompanhar a sessão: as edições
feitas no contêiner não voltam sozinhas, então faça push da branch ou mova a
sessão de volta.

Uma cópia de trabalho sem remoto de rede não pode se tornar um espaço de
trabalho isolado. Adicione um (`git remote add origin <url>`) ou mantenha a
sessão em um destino bare; o seletor diz qual é o caso.

## Mover uma sessão ativa

Use **Mover…** no menu de ações da sessão quando uma sessão ativa precisar
continuar com outro perfil, outro destino ou ambos. Mover é uma única operação
pertencente ao daemon: ela prepara e verifica o destino, interrompe o turno ativo
somente depois da sua confirmação, captura um ponto de controle verificado e
restaura a mesma sessão lógica no destino. Como o assistente de retomada, o
assistente de Mover pula a etapa de destino quando apenas um destino serve para a
sessão e ele não tem tamanho a definir.
A revisão de Mover continua disponível mesmo quando os dois seletores de destino
são pulados. Os campos Subagentes, Modelo e Esforço dela começam a partir da
política registrada da sessão. Trocar o perfil de destino preserva essa
política; somente uma edição explícita envia uma substituição.

O quanto é reconstruído depende do que muda. Quando o destino, os diretórios
anexados e a alocação de recursos continuam os mesmos, Mover substitui apenas o
harness, no lugar. Escolher outro destino bare na mesma máquina conta como
continuar igual: dois destinos bare locais, ou dois destinos bare SSH com a mesma
conexão, compartilham uma raiz de worker e um espaço de trabalho, de modo que a
sessão mantém o ambiente, não transfere arquivos, não mostra nenhuma página
**Escolher arquivos** e apenas registra o novo destino. No lugar, o contêiner ou
a raiz do worker bare, o espaço de trabalho, os arquivos não rastreados e os
caches de compilação são mantidos. Uma troca de perfil compatível também mantém o
worker instalado e os arquivos da conversa nativa: ela substitui a configuração e
as credenciais do perfil, inicializa os metadados de continuação do relay e
reinicia o harness. Ela não envia nem restaura o arquivo do resumo de transição
de volta no mesmo destino. Um worker instalado mais antigo passa por upgrade
quando necessário para ler a nova configuração de inicialização. Trocar para um
harness incompatível ou recuperar uma troca com falha restaura, em vez disso, o
resumo de transição verificado. A confirmação diz isso: "Apenas o harness e o
perfil são substituídos; o ambiente e o espaço de trabalho são mantidos." Quando o destino muda para outra máquina ou outro ambiente de execução,
Mover remove a origem e reconstrói o ambiente a partir do ponto de controle, o
que não migra um processo em execução, pacotes instalados, camadas do contêiner
nem arquivos fora do espaço de trabalho declarado. Esse ponto de controle guarda
apenas o estado do Git. Os arquivos não rastreados e os ignorados pelo Git não
são mantidos. `$MJ_KEEP_DIR` é copiado para o
destino e não faz parte de um ponto de controle de suspensão. De qualquer forma, o processo do harness antigo
para, então a memória dos processos em execução é perdida.

Um Mover que reconstrói o ambiente para os subagentes da sessão da mesma forma
que uma suspensão (consulte [Subagentes e suspensão](#subagentes-e-suspensão)), e
a confirmação avisa quando algum ainda está trabalhando. Um Mover no lugar os
mantém em execução quando o harness de destino tem as ferramentas de subagentes
do Mjolnir. Depois da troca, uma linha na conversa lista os subagentes que foram
mantidos, e o agente é instruído a coletar os relatórios deles de novo. Se o
harness de destino de um Mover no lugar não tiver essas ferramentas, Mover é
recusado enquanto um subagente estiver em execução. Um worker de origem anterior
ao protocolo de relay 32 não consegue mantê-los, então Mover os para, e a
confirmação avisa sobre isso.

Um Mover que reconstrói o ambiente copia o espaço de trabalho com o rsync, então
a máquina que executa o Mjolnir, a origem e o destino precisam ter o rsync.
O GNU rsync e o rsync incluído no macOS (incluindo o openrsync) são compatíveis.
Mover verifica as opções de transferência necessárias em todos os lados antes de
interromper a sessão.

Se uma troca no lugar falhar, ou se o daemon reiniciar enquanto ela é executada,
o Mjolnir não tenta de novo no lugar. Ele libera o ambiente e deixa a sessão
suspensa com o ponto de controle verificado dela, e a interface oferece tentar
novamente ou retomar com as configurações anteriores.

O visualizador web e a confirmação no terminal mostram a origem e o destino. Se
o perfil trocar de harness, o destino recebe o mesmo resumo de transição
limitado da transcrição usado pela retomada entre harness. As escolhas de
destino obedecem às regras atuais de compatibilidade da retomada; as
combinações de host e árvore de trabalho não compatíveis falham antes que a
origem seja interrompida.

Os prompts e os comandos de configuração na fila são listados durante a
confirmação.
**Descartar o trabalho na fila** é o padrão e deixa o destino ocioso.
**Executar o trabalho na fila** restaura as entradas na ordem original somente
depois que o destino estiver pronto. Um prompt ativo interrompido nunca é
reproduzido automaticamente.

Mover uma sessão local para um contêiner mostra a mesma prévia e os mesmos
avisos que [retomá-la](#retomar-uma-sessão-local-em-um-contêiner): o remoto que é
clonado, a branch, os commits sem push, os arquivos sem commit que são copiados
e se a cópia de trabalho fica para trás. `mj move` exibe essas linhas antes da
pergunta dele, e também com `--yes`.

O visualizador mantém fixos o dimensionamento de recursos e os diretórios
anexados do espaço de trabalho de origem. Ele oferece uma confirmação explícita
para limpar o dimensionamento de recursos herdado e usar os padrões do destino;
use o assistente de Mover no terminal quando precisar alterar os recursos
anexados.

Se a inicialização no destino falhar, a sessão continua suspensa com o ponto de
controle verificado dela, e a interface oferece tentar novamente ou retomar com
as configurações anteriores. Se a admissão na fila falhar depois que o destino
estiver pronto, o destino ativo é mantido para que os comandos aceitos não sejam
reproduzidos em outro destino. Fechar o navegador ou o terminal não cancela uma
movimentação; use explicitamente o controle de cancelamento da operação.

No Codex, o arquivo inclui a thread principal e os resultados dos agentes filhos exibidos na transcrição canônica dele, mas não os rollouts privados dos agentes filhos. Um agente filho parado não pode receber uma continuação depois da retomada.

## Importar uma sessão nativa de harness

O seletor de `prefix+g` também tem uma visualização Importação para sessões
criadas fora do Mjolnir. A importação é compatível com sessões de rollout do
Codex, Claude Code, Kimi Code, Grok Build, Muse Code, sessões SQLite do
OpenCode, registros do dsh-acp do DSH e conversas da Antigravity CLI. As sessões
do OpenCode precisam ter sido migradas para SQLite; os registros do armazenamento
da CLI do DSH e as sessões do Antigravity IDE não podem ser importados. As
importações do Muse mantêm os IDs de sessão nativos e permitem realocar o espaço
de trabalho. O Muse aceita uma única raiz de espaço de trabalho.

A visualização Importação e o `mj import` leem o diretório home de cada perfil ativado. Uma sessão executada pelo Mjolnir grava o histórico nativo no próprio diretório home preparado, nesta máquina como em qualquer outro destino, por isso ela nunca aparece na visualização Importação, e o comando de retomada do próprio harness, como `codex resume` ou `claude --resume`, também não a lista. Encontre-a na aba **Ativas**, **Suspensas** ou **Arquivadas**. Consulte [Histórico de sessões nativas](/pt-br/profiles/#histórico-de-sessões-nativas).

Para scripts, selecione um UUID nativo específico ou a sessão mais recente:

```sh
mj import codex --latest --bundle myapp --title "Investigate flaky tests"
mj import claude --session <native-uuid> --bundle myapp
mj import grok --latest --bundle myapp
mj import muse --session <native-uuid> --bundle myapp
```

As importações pelo dashboard que serão retomadas em um projeto Git bare mostram
as alterações sem commit e oferecem uma opção: **Criar uma cópia de trabalho
isolada**. Marque-a para criar um clone gerenciado limpo em
`.mj/clones/<session id>` na primeira retomada. As alterações da origem
permanecem na cópia de trabalho original. Desmarque-a para retomar nessa cópia
de trabalho original com os arquivos atuais. A importação em si não altera a
cópia de trabalho.

Feche o harness de origem antes de importar. Se ele alterar a sessão durante a importação, selecione-a novamente depois que ele parar. As versões de armazenamento nativo não compatíveis informam um erro em vez de importar um histórico parcial.

Os diretórios editados que não são Git ou que são provisórios são omitidos. Uma importação interativa pela CLI ou pelo dashboard mostra esses diretórios antes de prosseguir. No uso não interativo da CLI, passe `--allow-dirty` quando a cópia de trabalho tiver alterações sem commit e, quando aplicável, `--allow-omitted-non-git`. Consulte a [referência da CLI](/pt-br/cli-reference/#importar-uma-sessão-nativa) para todas as flags.

## Histórico de sessões

O Histórico de sessões do Mjolnir mantém um índice de histórico em texto
completo das sessões do Claude Code, do Codex e de outros harness. Ele usa o
formato de índice interoperável do
[SessionWiki](https://github.com/jbellis/sessionwiki), uma ferramenta separada.
A indexação está sempre ativada. A única configuração é por quanto tempo uma
sessão suspensa é mantida antes que a cópia do próprio Mjolnir seja removida:

```toml
[sessionwiki]
archive_after_days = 30
```

A página Histórico de sessões da tela Configurações mostra quanto disco as suas
sessões usam e, enquanto você digita um valor em **Arquivar após (dias)**, uma
estimativa do que esse valor liberaria. A estimativa cobre os pontos de controle
e os anexos de imagem e conta todas as sessões suspensas antigas, quer o índice
já as tenha alcançado ou não, de modo que descreve a política, e não a próxima
passagem horária.

### O que é indexado e quando

Uma sessão em execução é indexada a partir da transcrição que o daemon guarda, e
uma suspensa a partir do ponto de controle dela, de modo que uma sessão pode ser
pesquisada antes mesmo de ter sido encerrada. O daemon indexa quando inicia,
quando uma sessão chega ao estado suspenso, uma vez por hora, quando o Histórico
de sessões é aberto e quando um texto é digitado pela primeira vez no filtro de
Sessões. A primeira construção percorre o armazenamento de cada ferramenta e pode
levar muitos minutos em um corpus grande. As pesquisas continuam utilizáveis
durante a construção e mostram o progresso da sincronização; a consulta atual é
executada de novo quando a passagem solicitada termina.
Na caixa de diálogo do terminal, `/` ou um clique move o foco do teclado para a
pesquisa. O que é armazenado é a conversa: os prompts,
as respostas do agente, os títulos das chamadas de ferramentas, o título da
sessão e o diretório do projeto. Os históricos nativos do Codex, do Claude Code,
do Kimi Code, do Grok Build, do Muse Code, do OpenCode, do DSH e do Antigravity
são indexados quando o Mjolnir consegue ler os armazenamentos nativos deles. Cada
instância do Mjolnir indexa apenas as
próprias sessões, e todas elas compartilham o nome de ferramenta `mjolnir`, de
modo que uma única pesquisa cobre todas as instâncias:

```sh
sessionwiki search "flaky migration test"
sessionwiki list --tool mjolnir
```

A pesquisa encontra a sessão; dois comandos leem dentro dela, que é como um
agente examina um resultado sem trazer uma transcrição inteira para o contexto.
`sessionwiki grep --json "<text>" <id>` exibe uma linha JSON por mensagem
correspondente, cada uma com o índice dela e uma janela limitada de texto em
torno da correspondência.
`sessionwiki show <id> --jsonl` exibe a sessão inteira como um objeto JSON por
mensagem, em ordem, para que `sed` e `jq` possam selecionar e truncar a parte
que vale a pena ler.

### Metadados das sessões no índice

O Mjolnir marca cada uma das próprias sessões indexadas com o modelo de destino
em que ela foi executada, o perfil de harness que ela usou por último e o tipo
de harness, como
`mj-target:<target>`, `mj-profile:<profile>` e `mj-harness:<harness>`. As tags
são gravadas a cada sincronização e substituídas quando uma sessão é movida ou
troca de perfil, e `sessionwiki list` e `sessionwiki tags` as mostram como
qualquer outra tag. Elas existem porque o job de arquivamento destrói o registro
de uma sessão no próprio Mjolnir, então sem elas não restaria nada para dizer
onde uma sessão arquivada foi executada. A aba Arquivadas as lê para as colunas
PERFIL e DESTINO, e Restaurar abre no mesmo perfil e no mesmo destino. Um destino
que foi removido do `config.toml` desde então é mostrado exatamente como foi
registrado, e Restaurar recorre ao primeiro perfil e ao primeiro destino.

### Pesquisar na caixa de diálogo de sessões

Na aba **Ativas**, a caixa de pesquisa encontra imediatamente as sessões em
execução por nome, ID e espaço de trabalho a partir do próprio estado do
dashboard. Ela também pesquisa o índice em segundo plano, para que as outras
abas mostrem as contagens de resultados antes que você troque de aba. Nas três
abas de histórico, o índice fornece os resultados. Com a
caixa vazia,
cada aba lista o que sempre lista. Com uma consulta, cada aba lista apenas as
sessões que o índice retornou, na ordem em que o índice as classificou, e cada
linha traz o texto que a pesquisa encontrou. Isso inclui o texto que aparece
apenas dentro de uma transcrição e um título ou projeto que o índice conhece, de
modo que uma sessão de que você se lembra apenas por algo dito dentro dela pode
ser encontrada.

Abrir a caixa de diálogo inicia uma sincronização do índice. O título dos
resultados mostra a ferramenta que está sendo verificada e depois uma barra de
progresso e as contagens de sessões. Você pode pesquisar enquanto ela é
executada; a consulta atual é executada de novo quando essa sincronização
termina, de modo que as mensagens recentes aparecem sem que você precise digitar
de novo. O filtro de Sessões funciona da mesma forma: o primeiro texto dele
inicia uma sincronização, com o progresso abaixo da linha de criar/abrir/filtrar.
Limpar o filtro encerra esse episódio de pesquisa. Uma sincronização com falha
ou uma conexão interrompida mostra o erro no mesmo lugar. Reabra o Histórico de sessões, ou limpe o filtro e digite de novo, para tentar novamente.

Somente um índice gravado por um SessionWiki mais recente fecha a caixa de
pesquisa do Histórico de sessões
(consulte [Usar a mesma versão do `sessionwiki`](#usar-a-mesma-versão-do-sessionwiki)). As
abas e a navegação pelas linhas continuam funcionando enquanto o índice é
construído.

### A aba Arquivadas

A última aba da caixa de diálogo, **Arquivadas**, lista as sessões cuja cópia
ativa no Mjolnir não existe mais, mas cuja conversa o índice de histórico ainda
tem. O painel abaixo da lista mostra uma prévia da conversa da sessão
selecionada. O visualizador web tem a mesma pesquisa, a mesma seção Arquivadas,
a mesma prévia e o mesmo botão Restaurar.
Role a prévia com a roda do mouse ou clicando e arrastando a barra de rolagem
dela. Quando a pesquisa tem resultados na transcrição, use as setas para cima e
para baixo ao lado da contagem de resultados para ir ao resultado anterior ou ao
próximo; `N` e `n` também funcionam a partir da lista.

### Restaurar

Pressionar Enter em uma linha arquivada, ou **Restaurar** no visualizador,
inicia uma nova sessão e entrega a ela um resumo compactado da conversa antiga
como contexto oculto do primeiro prompt — a mesma compactação que o Mjolnir usa
quando uma sessão é movida entre harness. A nova sessão mantém o título da
sessão arquivada. Ela é aberta no repositório de origem da antiga cópia de
trabalho gerenciada da sessão arquivada, a menos que você indique outro
diretório de projeto. Esta é uma nova sessão, e não uma reativação: não há ponto
de controle a restaurar, então o espaço de trabalho começa do zero e apenas a
conversa é levada. Uma sessão arquivada sem nenhum prompt do usuário não pode
ser restaurada.

### O que o arquivamento exclui e mantém

Com `archive_after_days = N`, o job horário remove a cópia do próprio Mjolnir de
uma sessão suspensa há mais de N dias, mas somente depois de confirmar que o
índice de histórico guarda a conversa dela. Ele exclui o registro da sessão, o
arquivo do ponto de controle e os anexos de imagem da sessão. Para os clones
independentes, ele só faz isso quando o ponto de controle verificado não tem
arquivos sem commit nem stashes e quando cada commit e cada ref salvos foram
confirmados no remoto de push configurado. Uma branch que recebeu push pode ser
arquivada mesmo sem ter sido mesclada. Um status de publicação desconhecido
mantém o ponto de controle. As sessões mais antigas com árvores de trabalho
vinculadas mantêm a branch delas pela regra legada. Uma sessão com um
filho subagente que ainda não está pronto para ser arquivado espera a próxima
passagem. Deixe `archive_after_days` sem valor para manter todas as sessões para
sempre.

### Usar a mesma versão do `sessionwiki`

O Mjolnir traz o próprio port do SessionWiki e grava no seu índice normal do
SessionWiki. A ferramenta de linha de comando `sessionwiki` que você instala
precisa ser da mesma versão.
O SessionWiki reconstrói o cache de pesquisa quando a versão do esquema do
arquivo difere da que o programa espera. As suas tags, notas, resumos e sessões
arquivadas sobrevivem a uma reconstrução, mas a reindexação leva dezenas de
minutos em um corpus grande.

Quando um SessionWiki mais antigo gravou o índice, o Mjolnir o reconstrói na
própria versão e mostra o progresso da sincronização enquanto isso termina. Um
comando `sessionwiki` anterior à 0.34.1 o reconstrói de volta na próxima vez que
for executado, de modo que os dois se revezam reindexando tudo até que você faça
upgrade do comando. Quando um SessionWiki mais recente gravou o índice, o
Mjolnir o deixa como está, e a pesquisa continua fechada até que você faça
upgrade do Mjolnir.

O port deste build segue o crate `brokk-sessionwiki`, versão 0.34.30. Instale
a ferramenta correspondente com:

```sh
cargo install --locked brokk-sessionwiki@0.34.30
```

Se você instalou o pacote `sessionwiki` para um build anterior do Mjolnir,
remova-o primeiro com `cargo uninstall sessionwiki` ou
`npm uninstall --global @youdie006/sessionwiki`. Os dois pacotes instalam um
comando chamado `sessionwiki`.

## Recuperar um worker órfão

Se o host controlador travar ou o estado dele for perdido, um worker gerenciado de contêiner ou EC2 ainda pode estar ativo sem um registro de sessão correspondente. Procure esses recursos:

```sh
mj recover scan
mj recover scan --json
```

A varredura lista apenas os workers que esta instância do Mjolnir criou. Duas instâncias que compartilham um host de destino, como uma `--instance` de QA e a sua configuração padrão, nunca veem os workers uma da outra, a menos que você passe `--all-instances`, que também lista os workers de builds mais antigos que não trazem marca de instância. Adotar ou destruir um desses workers exige a mesma flag.

Adote um recurso depois de verificar os IDs de sessão e de destino informados:

```sh
mj recover adopt --session <session-id> --target <target-id>
```

Somente os workers current-v1 mais antigos sem marcadores de propriedade precisam de `--profile` e `--bundle`. Para excluir um órfão em vez disso, `mj recover destroy` exige o ID exato da sessão duas vezes — uma vez como `--session` e outra como `--confirm`. Esse caminho destrói o recurso gerenciado e só deve ser usado depois de verificar que ele não pode ser recuperado.

Depois de um upgrade do Mjolnir, os workers ativos são substituídos no próximo momento de inatividade, quando nenhum prompt, comando de shell ou trabalho na fila está ativo. Uma sessão continuamente ocupada mantém o worker original até ficar inativa ou ser suspensa.

Continue com [durabilidade e recuperação](/pt-br/durability/) para as garantias dos arquivos, ou com [solução de problemas](/pt-br/troubleshooting/) quando uma inicialização, um ponto de controle ou uma retomada falhar.

Consulte [Uso e cota](/pt-br/usage-and-quota/) para os detalhes do dashboard e do agendamento.

## Recuperação de cota

Quando um turno termina em um limite de assinatura, o Mjolnir retoma a sessão um minuto depois que o limite é redefinido, enviando um prompt fixo que pede ao agente que continue o trabalho que você já solicitou. Isso também se aplica aos turnos que o agente iniciou por conta própria e às sessões com trabalho em segundo plano ainda em execução. Se o limite de uso parou um objetivo do Codex, o Mjolnir retoma o objetivo em vez disso. Um objetivo que esgotou o próprio orçamento de tokens nunca é retomado automaticamente; retome-o você mesmo. Uma nova mensagem sua ou uma interrupção da sessão cancela uma recuperação pendente.

A sessão mostra **Verificando a cota** enquanto o Mjolnir calcula o horário de redefinição. A recuperação de cota depende do classificador Jev para reconhecer uma parada por cota, por isso segue a opção **Configurações → Privacidade → Jev (serviço hospedado)**: com `[jev] enabled = false`, ela não é executada. Ela ignora as sessões filhas. Os workers anteriores ao protocolo de relay 25 não são recuperados automaticamente até serem substituídos.

A ação de API `set-container-settings` aceita `resource_allocation`, por exemplo
`{"kind":"container","cpus":4,"memory_bytes":8589934592}`, junto com `session_id`
e `mounts`. Os antigos campos de string `cpus` e `memory` são recusados.
