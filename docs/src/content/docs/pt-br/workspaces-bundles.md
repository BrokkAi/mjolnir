---
title: Espaços de trabalho e bundles
description: Organizar as sessões do Mjolnir, compor projetos com vários repositórios, usar remotos Git pela rede e entender a memória persistente do projeto.
sourceHash: "efa0f473d8cd"
---

Espaços de trabalho e bundles resolvem problemas diferentes:

- Um **espaço de trabalho** é uma visualização nomeada do plano de controle. Ele
  agrupa as sessões ativas, os rascunhos e o estado de leitura de um contexto de
  operador.
- Um **bundle** é a forma configurada de um projeto. Ele diz a um destino
  gerenciado quais repositórios obter e qual deles é o diretório de trabalho
  principal do agente.

Eles são deliberadamente independentes. O mesmo bundle pode ser usado por
sessões em vários espaços de trabalho, e um espaço de trabalho pode conter
sessões de vários bundles. A memória persistente do projeto acompanha a
identidade do projeto, e não o nome do espaço de trabalho.

## Os espaços de trabalho organizam o dashboard

Execute `mj` para abrir um espaço de trabalho. Se não existir nenhum, o Mjolnir
cria um com o nome do diretório atual e depois deixa o dashboard pronto para uma
nova sessão explícita. Caso contrário, ele abre o espaço de trabalho solicitado
ou o aberto mais recentemente. Use uma destas formas quando quiser escolher
explicitamente:

```console
mj workspaces
mj --workspace "Release work"
```

`--workspace` compara os nomes sem diferenciar maiúsculas de minúsculas. Na
interface do terminal, um painel Espaços de trabalho com borda e três linhas fica
acima de Sessões. O botão `≡` à direita dele abre o gerenciador de espaços de
trabalho. Pelo teclado, foque o painel Espaços de trabalho, passe das abas para
`≡` com `Tab` ou `Right` e depois pressione `Enter`; `Shift-Tab` a partir do
painel Sessões também chega a ele. A paleta de comandos também lista
**Espaços de trabalho** (`prefix+shift+n`). Selecionar uma aba, ou
pressionar uma seta enquanto as abas dos espaços de trabalho estão em foco, altera
imediatamente o filtro das sessões ativas. As abas são visualizações
locais, de modo que as sessões em outros espaços de trabalho continuam em
execução de forma independente. O visualizador web mostra cada espaço de
trabalho como uma aba separada. A interface do terminal precisa de pelo menos 60
colunas.

O gerenciador pode criar, renomear e excluir espaços de trabalho e recuperar
rascunhos. Os nomes têm os espaços das pontas removidos, precisam ter de 1 a 64
caracteres Unicode, não podem conter caracteres de controle e são únicos sem
diferenciar maiúsculas de minúsculas. Portanto, `Release work` e `release work`
nomeiam o mesmo espaço de trabalho. Excluir o último espaço de trabalho deixa o
gerenciador aberto; o Mjolnir não cria uma sessão automaticamente.

### Espaços de trabalho sem um terminal

Um script não precisa do dashboard. `mj workspaces list` exibe os espaços de
trabalho, e `mj workspaces create <name>` cria um — ou seleciona aquele que já
tem o nome, portanto é seguro executá-lo antes de cada sessão. Os dois são
clientes simples de `GET` e `POST /api/v1/workspaces`; consulte a
[referência da API HTTP](/pt-br/api-reference/#listar-espaços-de-trabalho).

O `mj new` usa o espaço de trabalho do diretório do projeto ou o único espaço de
trabalho quando nenhum é indicado. Uma instância nova não tem nenhum; crie um
primeiro:

```console
mj workspaces create agents
mj new --workspace agents --project-directory . "Review this project"
```

O endpoint HTTP de criação de sessão só consegue deduzir o espaço de trabalho
quando existe exatamente um. Nenhuma das interfaces cria um espaço de trabalho
`default` implícito para uma nova sessão. Um simples `mj` continua criando o
primeiro espaço de trabalho do dashboard a partir do nome do diretório atual.

### O que pertence a um espaço de trabalho

Um espaço de trabalho é dono da apresentação ativa de:

- as sessões ativas e a ordem selecionada delas;
- as fronteiras de leitura de cada cliente;
- os rascunhos de terminal desvinculados; e
- os rascunhos de conversa de cada navegador.

O estado de leitura e os rascunhos do navegador são específicos de cada cliente,
de modo que abrir uma sessão no celular não consome o marcador de não lido de
outro terminal nem toma o texto não enviado dele. O daemon continua sendo o dono
das sessões propriamente ditas.

Os históricos suspensos são candidatos globais à retomada. Retomar um deles o
move para o espaço de trabalho a partir do qual você o retoma, mesmo que o
espaço de trabalho anterior dele tenha sido excluído. É por isso que excluir um
espaço de trabalho vazio sob outros aspectos não apaga o histórico das sessões
paradas.

### Excluir com segurança

Excluir um espaço de trabalho primeiro suspende as sessões ativas dele,
preservando cópias de recuperação verificadas e parando os subagentes do Mjolnir
delas. A confirmação também descarta os rascunhos desvinculados e o texto não
enviado da caixa de mensagem. Somente depois que todas as suspensões são
bem-sucedidas o Mjolnir remove o espaço de trabalho e os rascunhos dele.

Se uma suspensão falhar ou a exclusão for cancelada, o espaço de trabalho e os
rascunhos permanecem; as sessões já suspensas continuam suspensas. Tente
novamente depois de resolver a falha. Os históricos de sessão mantidos continuam
disponíveis no seletor global de retomada e podem ser retomados em outro espaço
de trabalho. Consulte [Durabilidade e recuperação](/pt-br/durability/) para as
garantias de destruição e de recuperação no nível da sessão.

Os espaços de trabalho são armazenados em `mj.sqlite3`, e não em `config.toml`.
Não adicione uma tabela `[workspaces]` ao arquivo de configuração.

## Os bundles definem projetos gerenciados

Os destinos de contêiner, de contêiner via SSH e EC2 começam a partir de um
bundle. Um bundle pode conter um único repositório ou reunir vários repositórios
em um monorepo virtual. O `primary_repo` dele se torna o diretório de trabalho da
sessão ACP; cada um dos outros membros é fornecido ao harness como uma raiz
adicional de espaço de trabalho.

```toml
[bundles.product]
primary_repo = "app"

[[bundles.product.repositories]]
id = "app"
github = "acme/app"
destination = "app"

[[bundles.product.repositories]]
id = "shared"
local = "/home/me/src/shared"
destination = "shared"
```

Isso produz um espaço de trabalho no destino conceitualmente assim:

```text
<workspace-root>/
├── app/       ← primary working directory
└── shared/    ← additional workspace root
```

Os IDs de bundle e de repositório usam de 1 a 64 letras ASCII, dígitos, `.`, `-`
ou `_`; `.` e `..` são inválidos. Os IDs de repositório precisam ser únicos dentro
do bundle, e `primary_repo` precisa nomear um deles.

Cada repositório declara exatamente uma origem:

- `github` aceita uma URL Git em qualquer host por HTTP(S), SSH (incluindo
  `user@host:path`) ou `git://`, além da forma abreviada `owner/repository` do
  GitHub. O Mjolnir remove as informações de usuário HTTP antes de salvar a
  origem. Os nomes de usuário SSH permanecem no endereço. Os repositórios
  privados fora do GitHub ainda não têm um caminho de credenciais nos
  contêineres.
- `local` indica um repositório Git absoluto do lado do controlador cuja
  configuração de remoto de rede é resolvida na criação da sessão. Os commits
  locais e a árvore de trabalho dele nunca são copiados para uma sessão isolada.

`destination` é um caminho relativo não vazio abaixo da raiz do bundle. Ele não
pode conter `.` nem `..`, e dois destinos não podem se sobrepor. Por exemplo,
`api` e `api/generated` não podem coexistir, porque um conteria o outro.

Para uma inicialização isolada com `mj new --project-directory PATH`, o Mjolnir
lê a URL de fetch de `origin` ou do único remoto da cópia de trabalho no host
controlador. Um projeto criado dessa forma usa essa URL tanto para fetch quanto
para push. A verificação prévia da inicialização interativa mostra o destino do
push.

Consulte a [Referência de configuração](/pt-br/configuration/) para ver todas as
formas de origem aceitas e as regras de validação.

### Escolher os arquivos do projeto no assistente

Em uma nova sessão no terminal ou na web, escolha um projeto salvo ou procure um
repositório.
No terminal, **Adicionar projeto** abre o navegador de projetos para um projeto
que não está salvo. Você não precisa criar nem nomear um bundle primeiro. O
seletor de projetos oferece:

- **Recentes**: escolher um projeto em que você já trabalhou.
- **GitHub**: navegar pelos repositórios disponíveis para a conta do GitHub já
  conectada no computador que executa o Mjolnir, ou pesquisar pelo nome. Se
  necessário, o seletor explica como instalar a GitHub CLI ou entrar nela nesse
  computador.
- **URL ou caminho** (terminal) ou **Colar URL** (navegador): informar uma URL
  Git, `owner/repository` ou o caminho de um repositório local existente. Os
  caminhos locais pertencem ao computador que executa o Mjolnir, e não ao
  celular ou ao dispositivo do navegador.
- **Pastas** (somente no navegador): abrir pastas, subir um nível e escolher um
  repositório Git sem digitar o caminho dele. Essas pastas também pertencem ao
  computador que executa o Mjolnir. No terminal, digite o caminho em **URL ou
  caminho**; ele completa os nomes das pastas enquanto você digita.
- **Novo** (terminal) ou **Criar um novo repositório no GitHub** (navegador): criar
  um repositório que ainda não existe e começar a trabalhar nele.

### Começar um projeto do zero

Informe um nome para o repositório, ou `owner/name` para criá-lo em uma
organização. O Mjolnir o cria com o login da GitHub CLI do computador que executa
o Mjolnir, portanto esse login precisa ter permissão para criar repositórios ali.
O repositório é privado, a menos que você selecione **Público**, e começa com um
README para ter uma branch padrão.

Em um destino executado diretamente em uma máquina, informe o diretório do
projeto e selecione **Criar um novo repositório no GitHub aqui**. Escolha uma
pasta que ainda não existe; o Mjolnir clona o novo repositório nela. Deixe o nome
vazio para usar o da pasta. Via SSH, a clonagem usa o Git da própria máquina, que
precisa de uma chave SSH ou de um auxiliar de credenciais para o GitHub; o Mjolnir
verifica isso antes de criar o repositório.

Se o nome já estiver em uso, ou se o repositório tiver sido criado mas uma etapa
posterior falhar, escolha **Usar o repositório existente** para continuar com ele.
O Mjolnir nunca exclui um repositório.

### Escolher um projeto existente

Escolha um repositório para seguir diretamente para a revisão da sessão. O
Mjolnir o salva para a próxima vez. No terminal, **Usar vários repositórios
juntos** permite selecionar vários projetos. No navegador, escolha **Selecionar
vários repositórios**, adicione repositórios do GitHub, de pastas ou de uma URL
colada e depois escolha **Usar projeto**.
O primeiro repositório é o principal, onde o agente começa; removê-lo torna o
próximo repositório o principal. As configurações existentes com vários
repositórios continuam disponíveis como projetos salvos. Edite `config.toml` para
ter um layout de repositórios personalizado.

**Projetos** salva o conjunto completo de repositórios, o repositório principal e
o layout. Um subdiretório, um link simbólico, uma árvore de trabalho vinculada e
uma URL do GitHub correspondente resolvem para o mesmo repositório. A identidade
acompanha o remoto de fetch rastreado pela branch padrão, de modo que trocar de
branch de funcionalidade ou usar um remoto de push separado não altera o
projeto. Selecionar um único repositório nunca adiciona outros membros de um
projeto salvo maior.

Na primeira descoberta, o Mjolnir lê os diretórios de projeto das dez sessões
nativas mais recentes em cada diretório home de harness configurado. Ele não
importa essas conversas. As aberturas seguintes de Projetos ou do seletor de
diretórios bruto são atualizadas a partir dos novos registros de sessão do
Mjolnir. Os diretórios indisponíveis são informados, os outros diretórios home
continuam, e **Tentar a descoberta novamente** tenta de novo os candidatos que
falharam. A resolução local usa o Git; a GitHub CLI só continua necessária para
a integração existente de navegação e autenticação do GitHub.

As definições salvas equivalentes são consolidadas. As sessões existentes mantêm
os IDs de repositório aceitos, o layout e as configurações de fetch e push delas,
e o histórico delas continua disponível pelos IDs de projeto antigos. Os layouts
personalizados e os repositórios principais diferentes continuam sendo projetos
salvos distintos.

As sessões isoladas começam na branch padrão do remoto de fetch. Os commits
locais não publicados e as alterações da árvore de trabalho são excluídos; a
revisão mostra a origem antes da inicialização. `git_ref` está obsoleto e é
rejeitado com orientações de migração.

Os ambientes de execução bare funcionam de outra forma. Uma nova sessão bare
seleciona um diretório absoluto existente em vez de um bundle configurado. Um
diretório bare local pode ser uma pasta simples; um diretório bare via SSH
precisa ser um projeto Git com commits. O diretório selecionado continua sendo o
diretório de trabalho da sessão. O histórico e a memória de uma sessão baseada
em Git compartilham a identidade do repositório com um projeto gerenciado de um
único repositório; as pastas locais simples usam o caminho canônico delas como
identidade do projeto.
A revisão final oferece **Criar uma cópia de trabalho isolada**, marcada por
padrão para uma cópia de trabalho principal e desmarcada para uma árvore de
trabalho vinculada existente. Quando marcada, o Mjolnir cria um clone
independente específico da sessão em `.mj/clones/` e deixa para trás as
alterações da árvore de trabalho de origem. Quando desmarcada, a sessão usa o
diretório selecionado diretamente. Consulte
[Destinos](/pt-br/targets/#ambientes-de-execução-bare).

## Repositórios do GitHub

Os membros do GitHub clonam a branch padrão da origem configurada deles. Para os
repositórios HTTPS privados, o Mjolnir procura um token em `GH_TOKEN`, depois em
`GITHUB_TOKEN` e depois na GitHub CLI autenticada. O token ativo é injetado nas
sessões gerenciadas não locais e mantido fora dos pontos de controle e dos
arquivos de recuperação.

Podman local, Docker local, Podman via SSH, Docker via SSH, Apple container e
Apple container em uma máquina SSH mantêm todos um cache somente leitura de
objetos Git no host do contêiner, em `~/.cache/mjolnir/git`. O Mjolnir atualiza
um espelho bare, cria um snapshot isolado por sessão com objetos imutáveis
ligados por hardlinks e permite que o clone do destino pegue objetos emprestados
dele. Se a preparação do cache não estiver disponível, a inicialização recorre a
um clone normal pela rede.

O cache pode conter objetos de repositórios privados e é criado com permissões
apenas para o usuário. Os espelhos sem uso são removidos depois de 30 dias, e o
conjunto de espelhos tem um limite flexível de 20 GiB, que descarta primeiro o
que foi usado há mais tempo. Os snapshots das sessões são removidos junto com os
contêineres delas.

## Caminhos locais e remotos de rede

Um membro `local` de um bundle é um caminho do lado do controlador usado para
resolver a configuração de fetch e de push pela rede dele. O Mjolnir cria um
clone independente no destino a partir da branch padrão anunciada pelo remoto de
fetch. O `origin` do destino mantém a URL de fetch e os destinos de push
configurados, incluindo um repositório de push separado quando houver um.

A cópia de trabalho de origem nunca é montada nem copiada para o destino, e o
Mjolnir não fornece um serviço Git baseado nela. Os commits não publicados, as
alterações preparadas, as alterações não preparadas e os arquivos não rastreados
ficam no host. Se a origem não tiver um remoto de rede utilizável, a criação
isolada falha antes do provisionamento; uma sessão local sem isolamento é a
única exceção sem remoto. Suspender uma sessão isolada salva o ponto de controle
dela e não publica uma branch na cópia de trabalho do host. As novas sessões
baseadas em rede podem ser retomadas a partir do ponto de controle salvo,
incluindo o trabalho feito depois do clone.

Os destinos gerenciados herdam uma pequena lista de permissões de configurações
Git úteis do controlador, incluindo identidade, comportamento de pull/rebase,
estilo de conflito, rerere e poda. Cada novo clone usa `push.default=current`,
para que um push normal publique a branch da sessão nos destinos de push
configurados. Os destinos não herdam configurações Git arbitrárias nem
auxiliares de credenciais.

## Comportamento com várias raízes

O repositório principal é o `cwd` da sessão. Os outros repositórios do bundle
são enviados pelo ACP como diretórios adicionais do espaço de trabalho, de modo
que um harness capaz pode raciocinar sobre o conjunto sem fingir que os
repositórios são uma única árvore Git. Cada repositório mantém o próprio `.git`,
a origem, a branch da sessão, o estado com alterações e o material de arquivo.

O ACP do Muse Code aceita apenas uma raiz de espaço de trabalho. Combine-o com um
bundle de um único repositório ou com um único diretório de projeto bare e não
adicione diretórios anexados. Os outros sete harness compatíveis, incluindo o
DSH, aceitam bundles com várias raízes.

Os diretórios anexados não são membros do bundle. Eles são recursos
complementares por sessão, selecionados no assistente de criação ou de retomada,
não recebem origens Git e têm um comportamento de cópia na gravação ou de snapshot
específico de cada destino. Consulte
[Ciclo de vida das sessões](/pt-br/sessions/) e [Destinos](/pt-br/targets/).

## Memória persistente do projeto

O Mjolnir dá às novas sessões um pequeno armazenamento persistente de
conhecimento com escopo no projeto. Ele é compartilhado entre os harness e as
sessões que resolvem para a mesma identidade de projeto:

- um repositório do GitHub é identificado pelo proprietário e pelo repositório
  em letras minúsculas;
- outro repositório de rede mantém o caminho do servidor dele, que diferencia
  maiúsculas de minúsculas;
- um repositório sem remoto de rede usa a raiz canônica do repositório,
  qualificada pelo host no caso de diretórios SSH;
- os projetos de um único repositório sem isolamento e gerenciados compartilham
  a memória do repositório; e
- um projeto com vários repositórios inclui o repositório principal, os membros
  e o layout, independentemente da ordem dos membros.

O nome do espaço de trabalho não faz parte dessa identidade. Portanto, dois
espaços de trabalho que usam o mesmo projeto compartilham a memória do projeto;
dois bundles diferentes não a compartilham só porque os nomes de exibição deles
coincidem.

### O que o agente vê

Cada sessão recebe um diretório privado de memória do projeto no perfil de
harness preparado dela. O Claude Code usa a integração nativa de memória de
projeto dele. Codex, Kimi e Grok recebem o diretório como uma raiz de espaço de
trabalho com leitura e gravação e usam as próprias ferramentas de arquivo para
editá-lo. O Muse pode acessá-lo diretamente porque a sandbox dele está
desativada. O contexto de inicialização informa o caminho aos agentes que não
são o Claude e fornece as primeiras 200 linhas ou 25 KiB de `MEMORY.md`, então
mantenha esse índice curto e, a partir dele, aponte para documentos específicos.
O servidor MCP `mj-memory` fornece apenas ferramentas de histórico de sessões e
de procedência do código.

Use `list_sessions` para explorar o histórico, `summarize_actions` para encontrar comandos recorrentes e `list_actions` para examinar exemplos.

Por padrão, `search_history` pesquisa as sessões de nível superior indexadas de
todos os projetos, e não apenas a memória persistente do projeto atual. Ele usa
o SQLite FTS5 com stemming Porter; use um `*` no final para prefixos. Passe IDs
de sessão para restringir a pesquisa. `read_session` expande um resultado e
percorre as mensagens indexadas página a página, incluindo deslocamentos para
mensagens longas. Os snapshots indexados podem estar atrasados em relação às
sessões ativas; as transcrições dos subagentes não são indexadas. Desative essas
ferramentas e a memória do projeto para uma sessão com
`mj new --no-project-memory`.

Para cada arquivo de memória dos agentes que não são o Claude, mantenha um fato
por documento Markdown, com frontmatter para `name`, `description` e
`metadata.type`. Adicione em `MEMORY.md` uma linha que aponte para cada arquivo.
Atualize uma nota existente em vez de duplicá-la e exclua as notas que estiverem
erradas. O Claude Code mantém as convenções nativas de memória dele. Consulte
[Limitações dos harness](/pt-br/profiles/#limitações-dos-harness).

Uma sessão pode começar sem nada disso. `mj new --no-project-memory` (ou
`"no_project_memory": true` na API de criação de sessões) não adiciona nenhum
contexto de inicialização, não prepara nenhum diretório de memória, desativa a
memória automática do Claude Code e deixa de fora as ferramentas de histórico do
`mj-memory`. Os subagentes da sessão herdam a escolha, e a memória dela não é
lida da cópia canônica do projeto nem sincronizada com ela. A escolha é
armazenada com a sessão e mantida ao retomar e ao Mover. As outras sessões não
são afetadas.

Em um bundle com várias raízes, o material de todo o bundle fica na raiz virtual,
e o material específico de um repositório pode ficar em
`/roots/<repository-id>/`.
O contexto de inicialização também informa ao agente qual ID de repositório
corresponde a cada raiz do espaço de trabalho.

### Gravações, limites e sincronização

Os arquivos de memória do projeto são sincronizados nos pontos de controle e têm
estes limites:

- nenhum limite de tamanho para o snapshot da memória do projeto; o protocolo de
  relay 44 e posteriores compactam as árvores com gzip para a transferência,
  dentro do limite de quadro de 8 MiB do relay;
- 1.024 bytes por caminho.

Os arquivos vazios, os componentes de caminho inseguros, os segmentos de caminho
ocultos ou reservados e a travessia de links simbólicos não são sincronizados.
Exclua um arquivo da réplica da sessão para removê-lo da memória do projeto no
próximo ponto de controle.

Cada sessão trabalha em uma réplica privada. Nos pontos de controle, o Mjolnir a
combina com a cópia canônica do controlador por meio de um merge de três vias,
linha a linha. As adições e as exclusões também são sincronizadas. Quando duas
sessões alteram as mesmas linhas, um modelo utilitário disponível mescla as
edições delas; se não houver nenhum disponível, a sessão que está sendo mesclada
prevalece. O Mjolnir não cria uma pasta de conflitos.

A cópia canônica fica em:

```text
<MJ_DATA_DIR or platform data directory>/projects/<project-key>/memory/
```

A memória é um contexto de fundo, e não o estado autoritativo do projeto. Os
agentes são instruídos a verificá-la em relação à árvore de trabalho. Não
armazene credenciais nem outros segredos nela; ela fica deliberadamente
disponível para todas as sessões desse projeto e é sincronizada nos pontos de
controle.

## Escolher o escopo certo

Use um espaço de trabalho para “quais sessões e rascunhos eu quero nesta
visualização?”. Use um bundle para “quais repositórios compõem este projeto?”.
Use a memória do projeto para pequenos fatos duráveis que o agente deve levar de
uma sessão para outra. Use o próprio repositório para o código-fonte, os
documentos de design e tudo o que pertence ao controle de versão.
