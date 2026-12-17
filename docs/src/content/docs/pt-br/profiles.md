---
title: Perfis e harness
description: Configurar contas, credenciais, skills, ambientes de execução e relatórios de cota do Codex (incluindo o Amazon Bedrock e provedores de modelos personalizados), do Claude Code, do Kimi Code, do Grok Build, do Muse Code, do OpenCode, do DSH, do Antigravity e do MiniMax Code.
sourceHash: "3a52de13543a"
---

Um perfil conecta o Mjolnir a um harness de agente de código instalado e a uma
conta. Crie vários perfis para várias contas, mesmo quando elas usam o mesmo
harness. Cada sessão nova ou retomada escolhe um perfil; o ID do perfil também
é a linha mostrada no painel Perfis do dashboard.

Os perfis apontam para diretórios home de harness no lado do controlador. Eles
não fixam um modelo nem um esforço de raciocínio. Escolha esses valores por
sessão com `/model` e `/effort`, para que as opções disponíveis venham do
catálogo atual do provedor.

Configure os subagentes do Mjolnir em **Configurações → Subagentes**. Defina um
modelo e, quando oferecido, o esforço para as tarefas **Simples**. **Sutil** é
opcional; se você definir essa opção, escolha um modelo mais inteligente ou um
esforço maior do que em Simples. Sutil não pode ser definido sem Simples. Essas
escolhas se aplicam a todos os destinos, a menos que você separe os destinos
YOLO, como descrito abaixo.

As sessões principais usam **Simples** para tarefas delimitadas com um único caminho
claro, como localizar e mapear código, executar comandos exatos de compilação,
teste ou verificação, e pequenas edições mecânicas. Elas usam **Sutil** para
implementações em vários arquivos, mesmo a partir de um design já definido,
execuções operacionais ou solução de problemas em várias etapas, diagnósticos
ambíguos, escolhas de design e trabalho com alto risco de bugs sutis. Com apenas
**Simples** configurado, as sessões principais delegam o trabalho delimitado e cuidam
elas mesmas do trabalho mais complexo.

**Oracle** também é opcional e independente dos outros dois: um consultor
somente leitura a quem o agente pode perguntar. Defina um modelo
forte para as perguntas somente leitura sobre as quais o agente principal não
tem certeza; as sessões passam então a ter uma ferramenta `ask_oracle`,
qualquer que seja a escolha de delegação delas. **Criar** e **Mover…** mostram
uma linha Oráculo quando um modelo está definido.

Todos os destinos usam as mesmas escolhas de Simples, Sutil e Oráculo. As
escolhas separadas para os destinos executados sem aprovações
(`[subagents.yolo.*]` e `use_same_on_all_targets`) foram removidas: os arquivos
mais antigos ainda são carregados, essas configurações são ignoradas e o
próximo salvamento as descarta.

**Criar** e **Mover…** oferecem **Nativos** (os subagentes do próprio harness),
**Mjolnir** (filhos que o Mjolnir inicia e acompanha) e **Nenhum**. Mjolnir
exige um perfil do Claude, Codex, DSH, OpenCode ou Antigravity e uma escolha
Simples configurada. O Antigravity oferece **Mjolnir** e **Nenhum**; os outros
harness oferecem as três opções.

Em um perfil sem uma escolha memorizada, **Criar** usa Mjolnir por padrão
quando disponível. Se Mjolnir estiver indisponível, usa Nativos nos harness com
subagentes próprios e Nenhum no Antigravity. **Mover…** mantém, por padrão, a
escolha de delegação da sessão.
O OpenCode não tem redirecionamento, então o relatório de um filho chega a uma
sessão principal do OpenCode quando o turno atual dela termina, e não entre as
chamadas de ferramentas. Um OpenCode anterior à 2.2.6 (por exemplo, em um
contêiner criado a partir de uma imagem mais antiga) carrega as ferramentas MCP
pouco depois de se conectar, por isso o worker segura o primeiro prompt dele por
250 ms. Com aprovações configuradas, o OpenCode pergunta antes de cada chamada
de `mj-agents`, e o
[guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) a revisa, como
revisa todas as chamadas de ferramentas do OpenCode que podem alcançar algo fora
do espaço de trabalho.
As sessões existentes mantêm a política registrada; deixar a escolha de Mover
inalterada a preserva.

Consulte [Uso e cota](/pt-br/usage-and-quota/) para o Dashboard de uso e o agendamento por cota.

## Uso por sessão

Abra o menu do título **Perfis** do dashboard e escolha **Uso por sessão**, ou
encontre essa opção na paleta de comandos. Cada sessão principal mostra o uso
registrado por modelo e o custo estimado de API, incluindo os subagentes do
Mjolnir dela. As linhas são ordenadas pelo custo total, do maior para o menor.
A contabilidade mantida dos subagentes destruídos continua contando para a
sessão principal deles.

O uso dos subagentes nativos do Claude também conta quando a ponte informa um
detalhamento por modelo. Essas contagens incluem chamadas internas, como a
compactação. Os turnos registrados anteriormente que descartaram esse
detalhamento não podem ser divididos por modelo retroativamente.

O menu suspenso de perfis começa em **Todos**. Escolher um perfil conta apenas
os turnos executados nesse perfil, onde quer que estejam na árvore de
subagentes de uma sessão principal, e continua mostrando-os sob a sessão principal. Por
exemplo, uma sessão do Claude cujos subagentes foram executados em `codex2`
aparece em `codex2` com o custo dos turnos desses subagentes. As sessões principais no
perfil escolhido aparecem mesmo quando não têm uso no período. As versões
anteriores não registravam o perfil de cada turno, então os turnos delas contam
no perfil que a sessão tinha no momento do upgrade, e o uso dos subagentes
destruídos antes do upgrade aparece apenas em **Todos**. O gráfico mostra as
últimas 24 horas do relógio. Clique em uma barra para selecionar uma hora,
clique com Ctrl para marcar ou desmarcar uma hora, clique com Shift para
selecionar um intervalo a partir da última hora clicada ou clicada com Ctrl, ou
clique com Ctrl+Shift para adicionar um intervalo.
Clicar com Ctrl a partir do gráfico completo remove essa hora da seleção. As
teclas de seta selecionam uma hora; Enter restaura as 24. Marque **Incluir
sessões suspensas** para incluir as sessões principais inativas. O relatório é
atualizado a cada trinta segundos, e **Atualizar** o recarrega imediatamente.

Os custos pressupõem as tarifas base padrão de tokens da API, incluindo as
leituras de cache e as gravações de cache padrão, mesmo para perfis de
assinatura. Eles excluem ferramentas e os adicionais de velocidade, região ou
contexto longo. Somente os turnos concluídos com relatórios de uso completos
entram nas estimativas. Um **+** marca uma contabilidade parcial, e **sem preço**
marca modelos ou contadores que não podem ser precificados com as informações
registradas.

## Histórico de cota

Para o dashboard e a seleção por cota, consulte [Uso e cota](/pt-br/usage-and-quota/). Os detalhes do banco de dados abaixo são para inspeção avançada.

Enquanto o daemon está em execução, ele registra o resultado de cada
atualização de cota na tabela `quota_history` do banco de dados `mj.sqlite3`
dele. Os perfis normalmente são atualizados a cada dez minutos; os limites de
taxa dos provedores podem aumentar o intervalo. As sondagens manuais e outras
sondagens solicitadas também contribuem. O histórico começa na primeira
atualização depois do upgrade; os relatórios armazenados anteriormente em cache
não são preenchidos retroativamente. As reutilizações do cache na
inicialização não adicionam amostras. O histórico não expira automaticamente e
sobrevive à remoção de sessões ou de perfis.

Cada linha tem um `id`, um `profile_id`, um `harness`, um carimbo de data e hora
`sampled_at_epoch_seconds` (segundos Unix em UTC, no início da atualização), uma
`identity` de configuração com hash e um `body` JSON com o relatório de cota
completo. A identidade distingue as alterações na fonte de cota de um perfil;
ela não identifica a conta da assinatura. Os perfis que compartilham uma conta
podem informar a mesma franquia. Várias sondagens podem compartilhar um carimbo
de data e hora; `id` as distingue.

O relatório guarda todas as janelas, incluindo as franquias específicas de
modelo, as porcentagens restantes, o uso e os limites informados, os horários
de redefinição e as redefinições acumuladas, quando disponíveis. Essas são as
leituras de cota normalizadas, antes de preencher dados de redefinição ausentes
a partir do cache ou de substituir janelas anteriores depois de uma sondagem
com falha. As leituras inalteradas e as falhas também são guardadas. Os valores
ausentes continuam desconhecidos; os perfis cobrados pela API e os que não
informam cota não têm janelas de cota. Um leitor de cota pode reutilizar a
própria resposta recente do provedor; a amostragem não garante uma nova medição
do provedor.

Por exemplo, abra o banco de dados com `sqlite3 -readonly /path/to/mj.sqlite3`
e liste as janelas de um perfil:

```sql
SELECT h.id, datetime(h.sampled_at_epoch_seconds, 'unixepoch') AS sampled_utc,
       h.identity, w.value ->> '$.label' AS window,
       w.value ->> '$.model_scope' AS model_scope,
       w.value ->> '$.remaining_percent' AS remaining_percent,
       w.value ->> '$.used' AS used, w.value ->> '$.limit' AS allowance,
       w.value ->> '$.duration_seconds' AS duration_seconds,
       w.value ->> '$.resets_at_epoch_seconds' AS resets_at_epoch_seconds,
       h.body ->> '$.banked_resets' AS banked_resets,
       h.body ->> '$.error' AS error,
       h.body ->> '$.extra' AS note,
       h.body ->> '$.rate_limited_until_epoch_seconds' AS probe_held_until
FROM quota_history h
LEFT JOIN json_each(h.body, '$.windows') w ON true
WHERE h.profile_id = 'codex'
ORDER BY h.sampled_at_epoch_seconds, h.id, w.key;
```

A junção à esquerda inclui as sondagens com falha e os relatórios sem janelas.
Para uma análise de custos, compare as reduções dentro da mesma identidade de
configuração, janela, escopo de modelo e período de redefinição com as
estimativas de custo de API de **Uso por sessão** para esse perfil e esse
período. As franquias curtas e semanais se sobrepõem; não as some. As
redefinições, o uso de redefinições acumuladas, as porcentagens arredondadas,
os intervalos entre as amostras, os relatórios de tokens incompletos e o uso da
conta fora do Mjolnir limitam a precisão. Uma redefinição entre as sondagens
pode esconder consumo. O histórico não registra o preço da assinatura nem as
mudanças de plano, então forneça esses dados separadamente. Para um período
comparável, o desconto efetivo é
`1 - subscription cost / estimated API cost` quando o custo de API estimado é
positivo. Estimar um plano totalmente usado a partir de uma cota parcialmente
usada também pressupõe que a combinação de modelos e a cobrança de cota
continuem comparáveis.

## Harness compatíveis

| Harness | `kind` | Variável do diretório home | Diretório home convencional | Marcador de autenticação | Aprovações do guardião em um destino sem isolamento |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | `CODEX_HOME` | `~/.codex` | `auth.json`, ou `config.toml` para um provedor com chave de API | sim |
| Claude Code | `claude` | `CLAUDE_CONFIG_DIR` | `~/.claude` | `.credentials.json` | sim |
| Kimi Code | `kimi` | `KIMI_CODE_HOME` | `~/.kimi-code` | `credentials/kimi-code.json` | sim (guardião do Mjolnir) |
| Grok Build | `grok` | `GROK_HOME` | `~/.grok` | `auth.json` | sim |
| Muse Code | `muse` | `XDG_CONFIG_HOME` (pai do diretório home) | `~/.config/muse` | `auth.json` | sim |
| Muse Code (ACP nativo) | `muse-native` | `XDG_CONFIG_HOME` (pai do diretório home) | `~/.config/muse` | `auth.json` | sim (juiz de aprovações do Muse) |
| OpenCode | `open-code` | `XDG_CONFIG_HOME` (pai do diretório home) | `~/.config/opencode` | um login em `opencode.db` ou uma chave de provedor no ambiente | sim (guardião do Mjolnir) |
| DSH | `dsh` | `DSH_ACP_DATA_DIR` | `~/.dsh` | `DEEPSEEK_API_KEY` salva no DSH ou no ambiente | sim (guardião do Mjolnir) |
| Antigravity | `antigravity` | `MJ_ANTIGRAVITY_HOME` | `~/.gemini` | `antigravity-cli/antigravity-oauth-token` | sim (guardião do Antigravity) |
| MiniMax Code | `mcode` | `MINIMAX_DATA_DIR` | `~/.minimax` | `MINIMAX_API_KEY` no ambiente do perfil | sim (guardião do Mjolnir) |

`muse` e `muse-native` controlam a mesma
instalação do Muse Code, respectivamente por meio da ponte externa
`@brokkai/muse-acp` e por meio do subcomando `muse acp` do próprio Muse; eles
mantêm perfis separados e sessões separadas, e a detecção automática adiciona
apenas `muse`. Um perfil cujo `kind` é `mimo`, do harness MiMo Code removido, é
ignorado com um aviso quando a configuração é carregada e é removido do arquivo
no próximo salvamento. O Codex pode usar os provedores do Amazon Bedrock
integrados a ele; consulte [Codex no Amazon Bedrock](#codex-no-amazon-bedrock).
Ele também pode se autenticar com uma chave de API em um provedor personalizado;
consulte [Codex com um provedor personalizado](#codex-com-um-provedor-personalizado).

Uma sessão nunca é executada a partir do próprio diretório home do perfil. Cada
sessão, em qualquer destino, incluindo um ambiente de execução bare nesta
máquina, é executada a partir de uma cópia preparada do diretório home que
pertence à sessão, e a variável do diretório home do harness aponta para essa
cópia. Consulte
[O que o diretório home preparado de uma sessão contém](#o-que-o-diretório-home-preparado-de-uma-sessão-contém).

A configuração da primeira execução e **Detectar perfis** verificam primeiro a
variável do diretório home e depois procuram no local convencional. A descoberta
também trata uma chave de API no ambiente com que o Mjolnir
foi iniciado como sinal de instalação de um harness que se autentica sem login,
como `DEEPSEEK_API_KEY` para o DSH. Um diretório home detectado se torna o
caminho `home` explícito em `config.toml`; as sessões seguintes usam esse
caminho configurado.

Kimi Code, OpenCode e DSH não têm guardião próprio. O Kimi Code pergunta antes
de usar ferramentas de acordo com as regras de permissão dele, o OpenCode
pergunta antes de cada chamada de ferramenta que pode alcançar algo fora do
espaço de trabalho (um hook que o Mjolnir adiciona com aprovações configuradas,
já que o padrão do próprio OpenCode não pergunta nada), e o DSH pergunta antes de
cada gravação, comando e chamada de ferramenta MCP que não seja do próprio
Mjolnir, mas os três executam comandos no host sem sandbox. Em um destino sem
isolamento, o
[guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) responde às
solicitações de permissão que chegam ao Mjolnir a partir de qualquer harness. Um
modelo Jev local, o Wolf Defender, pode aprovar ações curtas que ele avalia como
fortemente alinhadas à sua tarefa. As outras ações vão para o modelo utilitário
direto configurado, ou para uma revisão separada no harness e no modelo da
sessão quando nenhum está configurado. Esses revisores recebem instruções do
projeto, de tamanho limitado, a partir de `AGENTS.md`. Qualquer perfil pode
[desativá-lo](#desativar-o-guardião-do-mjolnir).
O guardião nativo do Muse é
a revisão automática do muse-acp, ou o próprio juiz de aprovações do Muse em um
perfil `muse-native`; consulte [Limitações dos harness](#limitações-dos-harness).
Os ambientes de execução de contêiner e as
máquinas EC2, por sua vez, executam todos os harness sem restrições dentro do
limite de isolamento. Consulte
[Destinos](/pt-br/targets/) e [Limites de segurança](/pt-br/security/).

## Antigravity

O Mjolnir fixa o Antigravity 1.5.31 para o ambiente de execução gerenciado
dele. O executável é `agy`; uma instalação existente no ambiente precisa estar
no PATH ou em `~/.local/bin/agy` no destino. A descoberta de perfis verifica
`MJ_ANTIGRAVITY_HOME` e `~/.gemini`; use **Entrar** em Perfis de agente ou
`mj login --profile <profile>` para entrar. As sessões usam um diretório home
preparado, e não o diretório home do perfil diretamente.

O Antigravity informa os pools de cota do Google para Gemini, para Claude & GPT
e, quando informado separadamente, para Argon. O Mjolnir seleciona a cota de
acordo com o pool do modelo. Defina `third_party_models = false` em um perfil do
Antigravity para excluir o pool Claude & GPT e os modelos dele. Nos destinos com
aprovações configuradas, o modo Auto do Antigravity usa o próprio revisor para
os comandos que saem da sandbox do terminal dele; os destinos sem restrições
usam o modo de ignorar permissões dele. Consulte
[Limites de segurança](/pt-br/security/). O Antigravity oferece a delegação do
Mjolnir ou Nenhum, e não a opção de subagentes Nativos.

## Codex no Amazon Bedrock

O Codex 0.159.1 inclui os provedores integrados `amazon-bedrock` e
`amazon-bedrock-runtime`. Selecione um deles diretamente no `config.toml` do
diretório home do perfil; ele não precisa de uma tabela
`[model_providers.<id>]`, de `base_url`, de `wire_api` nem de uma chave de API.
O Codex assina as solicitações com o AWS SigV4 usando a cadeia de credenciais da
AWS dele, que pode usar credenciais do ambiente, um perfil da AWS ou uma função
de instância do EC2.

Para o GPT-6 Luna por meio de um perfil de inferência do Bedrock Runtime,
coloque isto em `/home/ubuntu/.codex-bedrock/config.toml`:

```toml
model = "global.openai.gpt-6-luna"
model_provider = "amazon-bedrock-runtime"
model_reasoning_effort = "high"

[model_providers.amazon-bedrock-runtime.aws]
region = "us-east-1"
```

`aws.region` é uma substituição opcional do Codex. O Codex também pode ler
`AWS_REGION` ou `AWS_DEFAULT_REGION`. Configure o perfil do Mjolnir assim:

```toml
[profiles.bedrock-luna]
kind = "codex"
home = "/home/ubuntu/.codex-bedrock"

[profiles.bedrock-luna.environment]
AWS_REGION = "us-east-1"
AWS_DEFAULT_REGION = "us-east-1"
```

O Mjolnir passa as entradas de ambiente do perfil para o harness nos destinos
locais, de contêiner e remotos. Use `{ from_env = "AWS_PROFILE" }` para um nome
de perfil da AWS vindo do ambiente com que o Mjolnir foi iniciado, ou
`{ from_secret = "NAME" }` para chaves de acesso ou tokens de sessão da AWS. Os
arquivos de configuração e de credenciais da AWS indicados por
`AWS_CONFIG_FILE` e `AWS_SHARED_CREDENTIALS_FILE` precisam existir no destino
em que o Codex é executado. Uma função de instância do EC2 não precisa de
variáveis de chave nem de arquivos de credenciais. Para sessões Podman no EC2,
defina como `2` o limite de saltos da resposta de metadados de instância do
host, para que o contêiner consiga alcançar o IMDS, e deixe
`AWS_EC2_METADATA_DISABLED` sem valor ou como falso.

A conta da AWS precisa ter o acesso ativado para o modelo do Bedrock e o perfil
de inferência solicitados. `mj models --profile bedrock-luna` pede ao Codex o
catálogo integrado do Bedrock; o Mjolnir não tenta buscar `/models` com uma
chave de API. Se o Codex não informar nenhum modelo, o comando diz isso, e o
`model` configurado no `config.toml` continua sendo o padrão do perfil.

### Limitar as credenciais da AWS que as sessões recebem

Por padrão, as sessões de contêiner e SSH de um perfil do Bedrock recebem uma
cópia das credenciais da AWS do host controlador, de modo que o código em uma
sessão pode fazer tudo o que essa identidade pode. Para dar a cada sessão
credenciais limitadas a uma única função do IAM, adicione uma tabela ao perfil.
Isso funciona igualmente para perfis do Bedrock do Claude Code e do Codex:

```toml
[profiles.bedrock-luna.aws]
role_arn = "arn:aws:iam::123456789012:role/mj-bedrock-session"
# session_policy = '{"Version":"2012-10-17","Statement":[...]}'
# session_policy_arns = ["arn:aws:iam::aws:policy/AmazonBedrockReadOnly"]
# duration_seconds = 3600
# source_identity = true
```

O Mjolnir assume a função (AWS `sts assume-role`) com o login da AWS do host
para cada sessão, dá à sessão da função o nome `mj-<session id>` para que o
CloudTrail mostre qual sessão fez cada chamada e instala as credenciais
temporárias na sessão. Ele as renova quando metade da validade delas já passou.
As credenciais do próprio host ficam no controlador.

`session_policy` (JSON inline) e `session_policy_arns` (políticas gerenciadas)
restringem ainda mais a função para a sessão; elas só podem remover permissões,
nunca adicioná-las. Sem nenhuma das duas, o Mjolnir usa uma política integrada
que permite invocar e listar modelos do Bedrock e nada mais.
`duration_seconds` usa por padrão o próprio padrão da AWS, 3600, e pode ir de
900 até a duração máxima de sessão da função; a AWS rejeita outros valores.
`source_identity = true` também define o `SourceIdentity` da AWS, que a política
de confiança da função precisa permitir com `sts:SetSourceIdentity`.

O login da AWS do controlador (o `AWS_PROFILE` do perfil, ou o padrão) precisa
de `sts:AssumeRole` na função, e a política de confiança da função precisa
nomear esse login. O `mj doctor` assume a função uma vez para verificar isso. Se
a AWS recusar, uma nova sessão não é iniciada e mostra o erro da AWS e o que
alterar. Uma sessão em execução mantém as credenciais restritas que o Mjolnir
emitiu até que expirem, e tem retiradas quaisquer outras credenciais da AWS que
tenha (as do próprio host, de antes de você adicionar a função); a outra
sincronização da sessão continua, e a falha é informada. Você também pode
remover a tabela para voltar a
copiar as credenciais do host. Uma tabela que não pode se aplicar a uma sessão
não tem efeito nela: as sessões começam sem ela, com um aviso que indica o
motivo, e o `mj doctor` avisa, por destino. Os motivos são um perfil que não se
autentica com a cadeia de credenciais da AWS, um destino local sem isolamento
(ele lê os arquivos da AWS do próprio host), uma máquina EC2 (ela usa a função
de instância dela) e um destino ou perfil cujo ambiente define o próprio perfil
ou as próprias credenciais da AWS. Isso se aplica apenas às sessões de contêiner e SSH
que recebem credenciais sincronizadas: as sessões locais sem isolamento leem os
arquivos da AWS do host diretamente, as sessões EC2 usam a função de instância
delas, e uma chave de API do Bedrock (`AWS_BEARER_TOKEN_BEDROCK`) não é coberta.
A tabela é editada no `config.toml`; as Configurações a preservam, mas ainda não
oferecem um formulário para ela.

## Codex com um provedor personalizado

Um perfil do Codex não precisa falar com a OpenAI. O próprio `config.toml` do
Codex decide qual serviço ele usa, e o Mjolnir copia esse arquivo para o
diretório home preparado do perfil sem alterações. Aponte-o para outro serviço
que fale a API Responses e o perfil é executado pela mesma ponte do Codex que
qualquer outro, sem `mj login` e sem OAuth.

Escreva o provedor no `config.toml` do diretório home do perfil. Este exemplo usa
o GLM Coding Plan da Z.ai:

```toml
model = "glm-5.3"
model_provider = "zai"
model_reasoning_effort = "high"

[model_providers.zai]
name = "Z.ai coding plan"
base_url = "https://api.z.ai/api/v1"
env_key = "ZAI_API_KEY"
wire_api = "responses"
```

`wire_api` precisa ser `responses`; o Codex não aceita mais a forma
chat-completions. `env_key` indica a variável de ambiente que contém a chave de
API. Como no Codex usado sozinho, exportar essa variável é suficiente: quando o
perfil não a define, o Mjolnir a lê do ambiente com que foi iniciado e a passa
para a sessão. O perfil não precisa de nada além do diretório home dele:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
```

O daemon só vê as variáveis do ambiente em que foi iniciado, então exporte a
chave antes de executar `mj` e execute `mj daemon restart` depois de exportá-la
em um novo shell. Para manter a chave em um arquivo, coloque-a em
`secrets.toml`, ao lado de `config.toml`, e indique-a no perfil; uma entrada
definida pelo perfil sempre prevalece sobre o ambiente:

```toml
[profiles.glm.environment]
ZAI_API_KEY = { from_secret = "ZAI_API_KEY" }
```

Um perfil cuja chave não está definida em nenhum desses lugares não pode ser
iniciado: as sessões dele são recusadas com um erro que indica o perfil, a
variável e como fornecê-la, e o `mj doctor` informa o mesmo. O restante da
configuração, o daemon e todos os outros perfis continuam funcionando.

Um provedor pode, em vez disso, incluir a chave inline como
`experimental_bearer_token`. O Mjolnir lê essa chave da mesma forma que lê
`env_key`: o perfil fica autenticado, o catálogo do provedor é buscado com a
chave inline e preparado, o revisor do guardião é marcado, e o provedor pode
atender ao trabalho de cota e ao trabalho utilitário. Prefira `env_key`, porque
a forma inline grava a chave no `config.toml` do perfil, que é copiado para
todos os diretórios home preparados e viaja com a configuração.

O que muda para um perfil desse tipo:

- **Sem login.** `mj login` informa que o perfil se autentica com a chave de API
  dele e termina com um código diferente de zero. O perfil conta como
  configurado assim que o `config.toml` do Codex dele existe, então o
  `mj doctor` o informa como autenticado, sem linha de correção. Não há arquivo
  de credenciais a expirar, atualizar ou sincronizar com uma sessão em execução.
- **Os modelos vêm do provedor.** O Mjolnir busca o catálogo de modelos do
  provedor em `{base_url}/models` antes de cada inicialização e o prepara como
  `models.json` ao lado do `config.toml` preparado. Sem ele, o Codex ofereceria
  os nomes de modelos integrados da OpenAI e os enviaria ao seu provedor. Se o
  provedor estiver inacessível, o último catálogo que o Mjolnir buscou para o
  perfil é preparado no lugar. Se `config.toml` definir `model_catalog_json`, o
  Mjolnir ignora o arquivo indicado e aponta a configuração preparada para o
  próprio catálogo; o seu arquivo nunca é modificado. Use `models.json` para
  ajustar o catálogo.
- **As revisões do guardião são feitas no modelo flash mais recente** que o
  catálogo lista. O Mjolnir marca essa escolha em todas as entradas do catálogo,
  para que um modelo de sessão pesado não seja também o próprio revisor. Quando
  o catálogo não lista nenhum modelo flash, o Codex revisa com o modelo da
  sessão. Altere a escolha com
  [`guardian_review_model`](#escolher-o-modelo-de-revisão-do-guardião).
- **O catálogo fica no diretório home preparado.** Como toda sessão, a sessão é
  executada a partir de uma cópia preparada do diretório home do perfil, então o
  catálogo gerado nunca vai parar no seu próprio diretório do Codex.
- **A cota** é informada para os hosts da Z.ai (`api.z.ai`) e da Zhipu
  (`open.bigmodel.cn`), que publicam as janelas do Coding Plan. Um provedor em
  qualquer outro host, como a DeepSeek, é cobrado por uso, então o perfil dele
  mostra `API` na coluna de cota e conta como totalmente disponível ao
  classificar os perfis de subagentes.
- **A inferência utilitária depende do provedor.** Os perfis da Z.ai não podem
  fornecer a compactação de transcrições do próprio Mjolnir. Os perfis da
  DeepSeek podem, usando o endpoint chat-completions deles; consulte
  [Durabilidade e recuperação](/pt-br/durability/).

### Provedores que servem uma lista simples de modelos

Alguns provedores respondem a `GET {base_url}/models` com o formato de catálogo
do próprio Codex, `{"models": [...]}`, que traz uma descrição completa de cada
modelo. A Z.ai é um deles. A maioria dos provedores compatíveis com a OpenAI
responde, em vez disso, com a lista simples da OpenAI,
`{"object": "list", "data": [{"id": "..."}]}`, que traz apenas os ids dos
modelos. A DeepSeek é um desses:

```toml
model = "deepseek-flash"
model_provider = "deepseek"
model_reasoning_effort = "high"

[model_providers.deepseek]
name = "DeepSeek"
base_url = "https://api.deepseek.com/v1"
env_key = "DEEPSEEK_API_KEY"
wire_api = "responses"
```

O Mjolnir aceita os dois formatos. Para uma lista simples, ele cria uma entrada
de catálogo por id com padrões conservadores: uma janela de contexto de 128.000
tokens, a ferramenta de shell simples e nenhum nível de raciocínio, de modo que
uma sessão nesse modelo não oferece escolha de esforço, em vez de oferecer uma
que o provedor rejeitaria. Os modelos DeepSeek V4 (`deepseek-v4-*`), por sua
vez, recebem a janela de 1.000.000 de tokens deles e compactam automaticamente
em 800.000 tokens, o mesmo ponto que o próprio harness da DeepSeek usa.

O relatório de cota é separado do catálogo e cobre apenas os hosts da Z.ai
(`api.z.ai`) e da Zhipu (`open.bigmodel.cn`). Um perfil em qualquer outro
provedor, como a DeepSeek, mostra `API` na coluna de cota, porque é cobrado por
uso, e não por uma janela de assinatura. As sessões nele são executadas
normalmente.

Um perfil da DeepSeek também pode fornecer inferência utilitária para o
trabalho do próprio Mjolnir, como a compactação de transcrições. Ele tem a menor
precedência para esse trabalho e usa o modelo `deepseek-*flash*` mais recente
do catálogo mesclado. Um perfil da Z.ai (GLM) não fornece inferência
utilitária. Consulte
[Durabilidade e recuperação](/pt-br/durability/).

### Refinar o catálogo com o seu próprio `models.json`

Coloque um `models.json` no diretório home do perfil para corrigir ou ampliar o
que o provedor anuncia. Ele usa o formato de catálogo do Codex. Cada entrada é
associada ao catálogo buscado pelo `slug`; os campos que você escreve
substituem os da entrada buscada, e todos os outros campos são mantidos. Um
`slug` que o provedor não listou é adicionado ao catálogo. Por exemplo, para dar
ao modelo de raciocínio da DeepSeek os dois níveis de esforço dele:

```json
{
  "models": [
    {
      "slug": "deepseek-v4-pro",
      "supported_reasoning_levels": ["low", "high"]
    }
  ]
}
```

O Mjolnir mescla esse arquivo ao catálogo buscado a cada inicialização e grava o
resultado mesclado como o `models.json` preparado. O seu próprio arquivo nunca é
editado. Uma chave `model_catalog_json` no `config.toml` do Codex é ignorada: a
configuração preparada passa a apontar para o catálogo do Mjolnir, de modo que a
chave nunca chega a um destino como um caminho para dentro do seu próprio
diretório home.

### Escolher o modelo de revisão do guardião

Defina `guardian_review_model` no perfil para decidir qual modelo revisa uma
ação escalada:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
guardian_review_model = "glm-5.3"
```

Os valores aceitos são:

- `newest-flash`, o padrão quando a configuração está ausente: o modelo flash
  mais recente do catálogo mesclado faz a revisão. As versões são comparadas
  numericamente, então `glm-5.10-flash` é mais recente que `glm-5.3-flash`.
- `session`: nada é marcado, então o Codex revisa com o modelo que a sessão
  estiver executando. Isso custa mais e é a configuração a usar quando o modelo
  pequeno de um provedor revisa mal, por exemplo negando ações inofensivas.
- Qualquer slug de modelo do catálogo mesclado, como `glm-5.3` acima. Um slug
  que o catálogo não lista faz a inicialização falhar com um erro que indica o
  slug e os slugs que o catálogo lista, em vez de revisar silenciosamente com
  outra coisa.

A configuração se aplica apenas a um perfil do Codex com um provedor
personalizado, porque o Mjolnir só gera um catálogo para esses perfis. Defini-la
em qualquer outro perfil é um erro de configuração.

## Limitar os modelos que um perfil oferece

Alguns harness anunciam catálogos muito grandes. O OpenCode com uma chave do
OpenRouter lista várias centenas de modelos, e todos aparecem nos seletores de
modelo das sessões, nas escolhas de subagentes, nas vagas de revisão e em
Configurar automaticamente. O OpenCode ignora a `whitelist` e a `blacklist` de
provedor dele, por isso o Mjolnir tem a própria lista. Defina `models` no perfil
com os valores exatos de modelo que você quer oferecer:

```toml
[profiles.ds8bit]
kind = "open-code"
home = "/home/me/.opencode-ds8bit"
models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]
```

`mj models --profile ds8bit --unrestricted` exibe todos os valores que o perfil
anuncia, ignorando `models`. Sem `--unrestricted`, `mj models` exibe o que o
Mjolnir oferece. Um perfil sem `models`, ou com uma lista vazia, oferece tudo o
que anuncia. Você também pode editar a lista nas Configurações, em
**Modelos oferecidos** do perfil.

O modelo atual do perfil continua oferecido mesmo quando `models` o omite, para
que uma sessão nunca execute um modelo que o seletor dela oculta. As edições em
`models` entram em vigor sem redescobrir o catálogo do perfil. Um rascunho das
Configurações que altera apenas `models` mostra a lista salva nos seletores até
que você salve.

O `mj doctor` avisa quando um perfil ativado anuncia mais de 50 modelos e não
tem uma lista `models`, e mostra a linha a adicionar. Ele também avisa sobre as
entradas que o perfil não anuncia e sobre um modelo atual fora da lista. A
verificação lê o catálogo de um daemon em execução; sem um, ou enquanto a
descoberta ainda está em andamento, ela informa "Não verificado" e não falha.

## Escolher o modo de permissão do Claude

Em um ambiente de execução que mantém as aprovações configuradas (um ambiente
de execução bare nesta máquina, ou em uma máquina SSH com
`permissions = "guardian"`), as sessões do Claude são executadas por padrão no
modo Auto do Claude Code: o próprio classificador do Claude aprova ou nega cada
ação, sem perguntar a você. Defina `claude_permission_mode` em um perfil do
Claude para escolher outro modo para as novas sessões dele:

```toml
[profiles.claude]
kind = "claude"
home = "/home/me/.claude"
claude_permission_mode = "manual"
```

| Valor | Modo do Claude Code | Comportamento |
| --- | --- | --- |
| `auto` (padrão) | Auto | O classificador do Claude decide cada ação. |
| `accept-edits` | Accept edits | As edições de arquivos são executadas; todas as outras ações perguntam a você. |
| `manual` | Manual (`default`) | Todas as ações que precisam de permissão perguntam a você. |

Você também pode defini-lo nas Configurações, em **Modo de permissão do
Claude** do perfil do Claude. Cada sessão que o perfil inicia seleciona o modo
ao abrir, inclusive quando uma sessão existente é retomada, então uma alteração
vale a partir da próxima inicialização. Os ambientes de execução que permitem
todas as ações (contêineres, máquinas EC2 e máquinas SSH com
`permissions = "yolo"`) sempre executam o Claude com
`bypassPermissions`, seja qual for essa configuração. A configuração se aplica
apenas a um perfil do Claude; defini-la em qualquer outro perfil é um erro de
configuração.

## Desativar o guardião do Mjolnir

Em um ambiente de execução que mantém as aprovações configuradas, o
[guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) responde às
solicitações de permissão que chegam ao Mjolnir a partir de qualquer harness e
pergunta a você quando não consegue decidir. Para responder você mesmo às
solicitações pendentes, defina
`mjolnir_guardian = false` no perfil:

```toml
[profiles.opencode]
kind = "open-code"
home = "/home/me/.config/opencode"
mjolnir_guardian = false
```

O harness continua perguntando antes das mesmas ações, e cada solicitação abre o
formulário de permissão do Mjolnir. Você também pode desativar
**Guardian do Mjolnir** nas Configurações, na página do perfil. Cada sessão que
o perfil inicia lê a configuração ao começar, inclusive quando uma sessão
existente é retomada, então uma alteração vale a partir da próxima
inicialização. A configuração está disponível em todos os perfis. O harness
continua aplicando as próprias regras de aprovação e o revisor nativo dele. Os
ambientes de execução sem restrições ignoram o guardião do Mjolnir.

A configuração de nível superior `[guardian].enabled` também precisa estar
ativada para que as revisões do guardião dos perfis sejam executadas. Defini-la
como `false` desativa o guardião globalmente.

## Arquivos de perfil do Codex

O Codex lê arquivos de perfil ao lado do `config.toml` dele: `codex -p ds`
sobrepõe `$CODEX_HOME/ds.config.toml` ao `config.toml`. O Mjolnir oferece cada
um desses arquivos como um perfil próprio, para que você o escolha ao criar uma
sessão, na etapa **Perfil** ou com `mj new --profile codex-ds`.

Iniciar o `mj` detecta os arquivos. Para cada `<name>.config.toml` em um
diretório home do Codex detectado, ele adiciona um perfil chamado
`codex-<name>` que usa o mesmo diretório home com `codex_profile` definido. Você
também pode escrever um você mesmo:

```toml
[profiles.codex-ds]
kind = "codex"
home = "/home/me/.codex"
codex_profile = "ds"
```

A ponte pela qual o Mjolnir executa o Codex inicia o `codex app-server`, que
recusa `--profile`. Por isso, o próprio Mjolnir sobrepõe o arquivo da mesma
forma que o Codex. As tabelas são mescladas chave por chave em todos os níveis,
e qualquer outro valor no arquivo de perfil substitui o do `config.toml`. O
resultado mesclado é gravado no `config.toml` preparado de cada sessão. Os seus
próprios arquivos nunca são editados.

Tudo o que o Mjolnir lê da configuração do Codex usa o resultado mesclado: o
provedor de modelos, a forma como o perfil se autentica, o catálogo de modelos
do provedor, a cota e o modelo padrão. Um `ds.config.toml` que muda
`model_provider` para um [provedor personalizado](#codex-com-um-provedor-personalizado)
recebe o catálogo e o tratamento de chaves desse provedor, enquanto o perfil
`codex` simples mantém os dele.

O nome precisa usar letras ASCII, dígitos, `-` ou `_`, como `codex -p` exige.
Quando o arquivo indicado está ausente ou não pode ser interpretado, o perfil
fica inutilizável, e o `mj doctor` e cada inicialização informam isso. O próprio
Codex, em vez disso, seria executado silenciosamente sem o arquivo.

## Configurar um perfil

A forma mínima é:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
```

Os perfis ficam ativados por padrão. Defina `enabled = false` para manter a
configuração de um perfil sem permitir que o Mjolnir o selecione ou o sonde:

```toml
[profiles.codex-standby]
enabled = false
kind = "codex"
home = "/home/me/.codex-standby"
```

Um perfil desativado é omitido das escolhas de nova sessão, retomada,
movimentação, revisão, login, importação, Cota e modelo utilitário. As sessões
que já estão em execução com esse perfil continuam funcionando. Ative-o de novo
antes de começar um novo trabalho com ele.

Os seletores de nova sessão e de retomada também deixam de fora um perfil que
não está disponível: um a partir do qual o harness não consegue iniciar (por
exemplo, a chave de API dele não está definida) ou um cujo agente não existe
mais, ou seja, o diretório home dele não existe mais e o comando dele não está
no `PATH`. O seletor o indica abaixo da lista, com o motivo e a correção. O
Mjolnir verifica isso quando o dashboard inicia e sempre que um seletor é
aberto, e o perfil volta assim que uma verificação o encontra de novo. Cada
verificação também adiciona um perfil para um agente instalado depois que a
configuração foi escrita.

Os controles opcionais de ambiente e de compactação são úteis para instalações
não padrão nos destinos:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
context_window_bytes = 131072

[profiles.codex-work.environment]
PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
PROVIDER_SETTING = "value"
```

`home` não pode ficar vazio; use um caminho absoluto do lado do controlador. As
chaves de ambiente não podem ficar em branco nem conter `=`, e a variável do
diretório home do próprio harness não pode ser substituída ali.
`context_window_bytes`, quando presente, precisa ser de pelo menos 32768. É um
orçamento conservador de bytes usado quando o Mjolnir precisa compactar uma
transcrição entre harness; não é uma afirmação sobre tokens do modelo.

Para a tabela completa de campos e de validação, consulte a
[Referência de configuração](/pt-br/configuration/).

Um perfil do Codex que entra com o ChatGPT nunca recebe uma chave de API. O
Mjolnir remove `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` e
`OPENAI_BASE_URL` do ambiente do harness dele em todos os destinos, onde quer
que tenham sido definidas: nas configurações do perfil ou do destino, no perfil
do shell do destino ou em uma imagem de contêiner. Caso contrário, o Codex
poderia usar a chave no lugar do login. O log do worker informa quando ele
removeu uma delas. Um perfil entra com o ChatGPT, a menos que o `config.toml`
dele indique um provedor de modelos personalizado ou que o `auth.json` dele
registre `"auth_mode": "apikey"`. Esses perfis mantêm as variáveis.

### Descoberta do PATH

Em todos os ambientes de execução bare, seja nesta máquina, em uma máquina SSH
ou em uma máquina EC2, cada worker faz uma sondagem limitada do shell da conta e
o inicia como um terminal faz: como um shell de login interativo (`zsh -l -i`
para o zsh, `bash -l -i` para o bash e `argv[0]` de login com `-i` para o tcsh ou
o csh).
A sondagem começa com um ambiente limpo, de modo que
nada do que o processo que iniciou o Mjolnir exportou vaza para a sessão, mas
ela lê os mesmos arquivos de inicialização que um terminal lê. As ferramentas
que um gerenciador de versões adiciona ao `PATH` — nvm, pyenv, asdf, mise,
volta, sdkman ou Homebrew no Linux — ficam, portanto, visíveis para as sessões
sem configuração extra.

Aliases e funções de shell não são variáveis de ambiente, por isso nunca chegam
a uma sessão. Um `PATH` explícito em `[profiles.<id>.environment]` prevalece
sobre a sondagem. Os comandos de shell `!` solicitados pelo agente são
diferentes: eles são executados intencionalmente por meio de `bash -lc` no
ambiente de login do usuário da sessão.

As alterações na configuração do perfil entram em vigor depois que o worker
reinicia ou que a sessão é retomada. A reconciliação de credenciais e de skills
tem o próprio caminho de sincronização ao vivo, descrito abaixo.

## Fazer login

O fluxo guiado **Configurar agente gerenciado** cria um diretório home de perfil em
`<config dir>/profiles/<profile-id>/<harness>`, onde `<config dir>` é
`~/.config/mjolnir` no Linux ou o caminho em `MJ_CONFIG_DIR`. Esses diretórios
home pertencem ao Mjolnir, então o harness fixado dele pode criar ou migrar o
login com segurança, sem tocar em uma instalação de agente existente. O mesmo
fluxo está disponível na configuração inicial da primeira execução quando nenhum
agente instalado foi encontrado.

Para o Muse, configure `kind = "muse"` e um diretório home terminado em `muse`,
por exemplo `home = "/home/me/.config/muse"` ou `/home/me/accounts/work/muse`.
Use `kind = "muse-native"` com o mesmo diretório home para executar o servidor
ACP `muse acp` do próprio Muse em vez da ponte externa `muse-acp`. A descoberta
usa `$XDG_CONFIG_HOME/muse` quando essa variável está definida. O Mjolnir dá a
cada sessão uma cópia privada da configuração e guarda o histórico nativo na
árvore `.data/muse/` dessa cópia, inclusive em um ambiente de execução bare
nesta máquina. Não substitua `XDG_CONFIG_HOME` nem
`XDG_DATA_HOME` no ambiente do perfil.

Para o OpenCode, configure `kind = "open-code"` e um diretório home terminado em
`opencode`, por exemplo `home = "/home/me/.config/opencode"` ou
`/home/me/accounts/work/opencode`. A descoberta usa `$XDG_CONFIG_HOME/opencode`
quando essa variável está definida. O OpenCode 2 guarda os logins dele no banco
de dados dele, `opencode.db`, no diretório de dados dele:
`$XDG_DATA_HOME/opencode` (ou `~/.local/share/opencode`) para o seu próprio
`~/.config/opencode`, e `<home>/.data/opencode` para qualquer outro diretório
home. Esse banco de dados também guarda todas as sessões do OpenCode, por isso o
Mjolnir lê dele apenas os logins, em modo somente leitura. Um login do
OpenCode 1 em `auth.json`, no diretório de dados ou em `<home>/.data/opencode`,
onde o Mjolnir o guardava para o OpenCode 1, ainda chega às sessões até que o
OpenCode 2 assuma esse diretório, do mesmo modo que o próprio upgrade do
OpenCode 2 o leva. O Mjolnir dá a cada sessão uma cópia privada da configuração
com esses logins, que a sessão importa ao iniciar, e mantém o banco de dados da
própria sessão na árvore `.data/opencode/` dessa cópia, inclusive em
um ambiente de execução bare nesta máquina. Um login que você adiciona, altera
ou remove chega às sessões em execução em cerca de um minuto: cada uma recarrega
a sessão do OpenCode dela assim que fica ociosa, nunca durante um turno, e
continua a mesma conversa.
Os logins vêm apenas do perfil; um login feito dentro de uma sessão dura até a
próxima vez que essa sessão recarregar. Os pontos de controle guardam o banco de
dados da sessão sem os logins dele. Não
substitua `XDG_CONFIG_HOME` nem `XDG_DATA_HOME` no ambiente do perfil.

O OpenCode também entra em um provedor a partir de uma chave no ambiente dele,
como `DEEPSEEK_API_KEY` ou `OPENROUTER_API_KEY`, sem nenhum login. Como no
OpenCode usado sozinho, exportar a chave é suficiente: quando o perfil não a
define, o Mjolnir lê todas as chaves de provedor que o OpenCode fixado lê do
ambiente com que o Mjolnir foi iniciado e as passa para a sessão, junto com as
variáveis que um provedor no seu `opencode.json` ou `opencode.jsonc` lista em
`env` e qualquer variável que esse arquivo substitua como `{env:NAME}`. Um
login armazenado prevalece sobre uma chave para o mesmo provedor, como no
OpenCode. Exporte a chave antes de executar `mj` e execute `mj daemon restart`
depois de exportar uma nova;
o `mj doctor` indica as chaves que um perfil está usando.

O Mjolnir copia o `opencode.json` do perfil para cada sessão sem alterações e
adiciona as próprias regras de permissão por cima, de modo que qualquer
configuração do OpenCode nesse arquivo se aplica; com aprovações configuradas, o
[hook do guardião do Mjolnir](/pt-br/security/#a-política-de-execução-é-selecionada-pelo-ambiente-de-execução)
também faz uma ação permitida pelas suas regras perguntar, quando ela pode
alcançar algo fora do espaço de trabalho. Por exemplo, para definir um
modelo padrão e enviar todas as solicitações do OpenRouter para ele a um único
provedor, sem alternativa para outros:

```json
{
  "model": "openrouter/deepseek/deepseek-v4.1-flash-1017",
  "provider": {
    "openrouter": {
      "models": {
        "deepseek/deepseek-v4.1-flash-1017": {
          "options": {
            "provider": { "only": ["morph"], "allow_fallbacks": false }
          }
        }
      }
    }
  }
}
```

O objeto `provider` em `options` é a preferência de roteamento de provedores do
OpenRouter, enviada com cada solicitação. Os nomes dos provedores são as tags de
endpoint que `https://openrouter.ai/api/v1/models/<model>/endpoints` lista, como
`morph` para `morph/fp8`.

Para o DSH, configure `kind = "dsh"`, por exemplo com
`home = "/home/me/.dsh"`. A detecção aceita a CLI `dsh` da própria DeepSeek, o
diretório home `~/.dsh` dela ou `DEEPSEEK_API_KEY` no ambiente com que o Mjolnir
foi iniciado, de modo que uma chave sozinha basta para que um perfil seja
oferecido. O DSH executa o
[dsh-acp](https://github.com/BrokkAi/dsh-acp) 0.8.4 da BrokkAi, que serve o
ambiente de execução oficial e fixado do DSH por ACP. O DSH é dono das chamadas
de modelo, do loop do agente, das ferramentas, das permissões, dos clientes MCP,
da persistência das sessões e dos plugins; o dsh-acp é dono do protocolo ACP e
da projeção de replay. Ele não é o harness DeepSeek que versões anteriores
ofereciam como `kind = "deepseek"`; esse kind continua falhando ao carregar. O
diretório home do perfil é `DSH_ACP_DATA_DIR`; o Mjolnir coloca o diretório home
nativo do DSH no subdiretório `dsh-home/` dele. O diretório home do perfil
contém um `AGENTS.md` opcional, a projeção de sessões do dsh-acp e esse estado
nativo do DSH. O próprio dsh-acp lê `AGENTS.md` do diretório de dados, do
diretório de trabalho da sessão e de cada raiz adicional do espaço de trabalho.
Um `AGENTS.md` existente precisa ser um arquivo comum em UTF-8 de no máximo
1 MiB. O Mjolnir verifica o arquivo preparado do diretório de dados, incluindo
as notas que ele adiciona para descrever o ambiente de uma sessão de contêiner
ou EC2, e se recusa a iniciar uma sessão cujo arquivo viole qualquer uma dessas
regras. A recusa diz qual regra e por quanto, e o `mj doctor` informa o arquivo
do próprio perfil da mesma forma. Nada cria o diretório home automaticamente, e
ele é opcional: uma sessão prepara o próprio diretório home, que simplesmente
começa sem um `AGENTS.md`. Crie `~/.dsh` quando quiser manter instruções ali ou
mover o perfil; o `mj doctor` o informa como ausente até que você o crie. O
Mjolnir prepara as instruções dele como o `AGENTS.md` do diretório de dados e
limpa `DSH_ACP_SYSTEM_PROMPT` para que um shell de login do destino não possa
adicionar um prompt duplicado.
O arquivo preparado é o próprio `AGENTS.md` do perfil mais qualquer orientação
que o Mjolnir adicione para a sessão: uma nota de ambiente descartável nos
destinos de contêiner e EC2, notas sobre o armazenamento do contêiner e
instruções de subagentes quando a delegação a subagentes se aplica. Em um
destino bare local ou SSH sem nada disso, ele é o arquivo do perfil sem
alterações.

O DSH se autentica com uma chave de API da DeepSeek, `DEEPSEEK_API_KEY`. O
Mjolnir usa a primeira destas fontes que tiver uma:

1. A chave salva no próprio DSH, em `refs` no `.credentials.yaml` do diretório
   home do perfil (o próprio diretório home do DSH, `~/.dsh` por padrão), como as
   configurações de Models do DSH a gravam. O DSH recusa esse arquivo quando
   qualquer outro usuário pode lê-lo, então o Mjolnir ignora a chave dele nesse
   caso, passa para a próxima fonte e indica o arquivo (aplique `chmod 600`
   nele) quando nenhuma fonte tem uma chave.
2. `DEEPSEEK_API_KEY` no ambiente com que o Mjolnir foi iniciado.
3. `DEEPSEEK_API_KEY` em `.env` no diretório home do perfil.
4. O `environment` do perfil, por exemplo a partir de `secrets.toml`:

```toml
[profiles.dsh]
kind = "dsh"
home = "/home/me/.dsh"

[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
```

Quando a detecção adiciona um perfil do DSH e o `secrets.toml` ao lado de
`config.toml` define `DEEPSEEK_API_KEY`, ela grava essa entrada de
`environment` para você.

As três primeiras são os lugares que o DSH lê, então uma sessão usa a mesma
chave que o próprio `dsh` usa. Um login em uma conta da DeepSeek não é uma chave
de API: o dsh-acp não consegue enviá-lo, então um DSH conectado, mas sem nenhuma
chave, é recusado com esse motivo.

Não há login interativo, e `mj login` recusa o perfil. Um perfil sem a chave não
pode ser iniciado; a sessão recusada e o `mj doctor` dizem como fornecê-la.
Outras configurações do dsh-acp podem ir em `environment`:
`DEEPSEEK_BASE_URL` (padrão `https://api.deepseek.com`), `DEEPSEEK_MODEL`
(padrão `deepseek-flash`) e `DSH_ACP_MODELS` (padrão
`deepseek-flash,deepseek-v4-pro`). O Mjolnir é dono de `DSH_ACP_DATA_DIR`
(defina `home` em vez disso), de `DSH_ACP_DSH_HOME` (o estado nativo fica no
diretório home do perfil), de `DSH_ACP_SYSTEM_PROMPT` (coloque as instruções em
`AGENTS.md` no diretório home do perfil em vez disso) e de
`DSH_ACP_PERMISSION_MODE` (o modo de permissão do destino o decide). Um perfil
que define qualquer um deles em `environment` falha ao carregar.

Execute:

```console
mj login --profile codex-work
```

Você também pode entrar sem sair do dashboard: pressione `prefix+s` para abrir
as Configurações, escolha **Perfis de agente**, selecione um perfil e escolha
**Entrar**. O Mjolnir
passa o terminal para o mesmo fluxo de login e retoma o dashboard quando ele
termina. A lista Perfis de agente mostra o status de cada perfil salvo ao lado
dele —
`signed in`, `signed out`, `credential expired` ou os casos de chave de API e
sem login —, de modo que um perfil desconectado fica visível antes que uma
sessão falhe. Quando o Mjolnir não consegue inspecionar um login, a linha diz o
motivo (por exemplo, o item do Keychain do macOS do Claude Code).
`credential expired` significa que o harness registrou uma expiração de token de
acesso que já passou;
alguns harness o atualizam automaticamente no próximo turno. O status é uma
sondagem local das credenciais, e não uma verificação ao vivo no provedor, então
um token revogado pelo provedor continua aparecendo como `signed in` até que um
turno falhe. O botão fica
disponível para os perfis que já existem na configuração salva e não têm
edições não salvas; salve primeiro um perfil novo ou alterado.

Quando existe exatamente um perfil, `--profile` pode ser omitido. Com vários
perfis, ele é obrigatório. O Mjolnir define a variável do diretório home
selecionado e o ambiente do perfil, instala o harness fixado exato no próprio
cache e inicia esse harness como um agente ACP. Ele lê os métodos que a ponte
anuncia:

| Harness | O que `mj login` faz |
| --- | --- |
| Codex | `authenticate` do ACP para `chat-gpt` (navegador) ou `api-key` (chave no ambiente) |
| Claude Code | Nenhum método ACP; executa `auth login` pela CLI do Claude instalada no harness fixado do Mjolnir |
| Kimi Code | Executa o método ACP anunciado; recorre a `kimi login` apenas quando a ponte não consegue ser executada |
| Grok Build | Executa `grok login` para o método `grok.com` dele; recorre à CLI quando a ponte não consegue ser executada |
| Muse Code | Executa o método ACP `terminal` `muse-acp login` |
| OpenCode | Executa o `opencode auth login --standalone` fixado |
| DSH | nada; `mj login` recusa o perfil, que se autentica com `DEEPSEEK_API_KEY` |
| MiniMax Code | nada; `mj login` recusa o perfil, que se autentica com `MINIMAX_API_KEY` |

Use `--method <id>` quando uma ponte anunciar vários métodos. Use `--cli` para
pular o ACP e executar o comando do harness encontrado no `PATH`, que é o
comportamento das versões anteriores. Uma ponte que não anuncia nenhum método
utilizável recorre à CLI na mesma instalação fixada. Uma falha dentro de um
método ACP escolhido é informada, em vez de o Mjolnir tentar silenciosamente
outro fluxo.

Nos harness com login por ACP, entrar instala ou reutiliza o harness fixado,
então o controlador não precisa de uma instalação separada desse harness. O
agent-acp do Claude não anuncia nenhum método de login, então o Mjolnir executa
`auth login` pela CLI do Claude na instalação fixada. Um perfil que aponta para o
seu próprio diretório home do OpenCode ou do Muse entra, em vez disso, pela CLI
desse harness instalado: o Mjolnir nunca executa o binário fixado sobre um banco
de dados de login que não lhe pertence. Um perfil com o próprio diretório home
gerenciado pelo Mjolnir recebe o fluxo fixado. Os perfis com chave de API e os
perfis cujo harness está configurado para uma chave de API em vez de um login
nativo não têm login interativo.

No macOS, o Claude Code guarda o login dele em um único item do Keychain, e não
no diretório home
([anthropics/claude-code#20553](https://github.com/anthropics/claude-code/issues/20553)),
então `mj login` para um perfil do Claude deixa `CLAUDE_CONFIG_DIR` sem valor
nesse caso e entra nesse item único. Todos os perfis do Claude em um Mac o
compartilham.
O Mjolnir copia o login atual para o diretório home preparado de uma sessão
quando a sessão é executada em um contêiner ou em outra máquina, onde o
Keychain não está disponível. O Keychain continua sendo a referência a cada
inicialização. Um setup token armazenado tem precedência. Para uma sessão de
contêiner de longa duração, prefira o setup token, porque a permissão OAuth
copiada pode ser rotacionada enquanto as duas cópias ainda guardam o mesmo
refresh token.

Depois do login, o Mjolnir compara o marcador de autenticação antes e depois do
comando e informa se ele mudou. Uma atualização bem-sucedida é reconciliada com
as sessões ativas enquanto o daemon está em execução.

### Setup token de longa duração do Claude

A permissão OAuth normal do Claude é rotacionada. Um controlador e uma sessão
copiada podem disputar o uso do mesmo refresh token quando ele expira. Para
sessões gerenciadas de longa duração, crie um setup token que não é rotacionado:

```console
mj login --profile claude-work --setup-token
```

Isso executa `setup-token` pela CLI do Claude na instalação fixada do Mjolnir,
o verifica com `auth status` e o armazena no diretório de configuração do
Mjolnir, em:

```text
profiles/<profile-id>/claude-oauth-token
```

As sessões novas e retomadas o recebem como `CLAUDE_CODE_OAUTH_TOKEN`. Ele cobre
as solicitações aos modelos, mas não o Claude Remote Control nem os conectores
do claude.ai. Remova esse arquivo para fazer o perfil voltar às credenciais
sincronizadas normais. `--setup-token` só é válido para perfis do Claude; ele
conflita com `--method` e `--cli`.

## O que o diretório home preparado de uma sessão contém

Cada sessão é executada a partir de um diretório home preparado que pertence só
a ela. Em um ambiente de execução bare nesta máquina, ele é
`workers/<session id>/profile` no diretório de dados do Mjolnir
(`profiles/<session id>/muse` para o Muse); em um contêiner,
`/var/lib/hel/profiles/<session id>`; e em uma máquina SSH ou instância EC2,
`~/.local/share/hel/profiles/<session id>`. A variável do diretório home do
harness, como `CODEX_HOME` ou `CLAUDE_CONFIG_DIR`, aponta para ele, no macOS
como em outros sistemas.
Encerrar a sessão o remove.

O Mjolnir não copia um diretório home inteiro. Ele copia do diretório home do
perfil apenas esta lista de permissões:

| Harness | Entradas do diretório home preparado |
| --- | --- |
| Codex | `auth.json`, `config.toml`, `AGENTS.md`, `instructions.md`, `rules/`, `skills/` |
| Claude Code | `.claude.json`, `.credentials.json`, `settings.json`, `CLAUDE.md`, `skills/`, `plugins/` |
| Kimi Code | `credentials/`, `config.toml`, `device_id`, `AGENTS.md`, `SYSTEM.md`, `mcp.json`, `skills/`, `agents/`, `plugins/` |
| Grok Build | `auth.json`, `config.toml`, `AGENTS.md`, `agent_id`, `skills/`, `plugins/` |
| Muse Code | `auth.json`, `settings.json`, `trust.json`, `AGENTS.md`, `skills/`, `rules/` |
| OpenCode | `opencode.json`, `opencode.jsonc`, `AGENTS.md`, `skills/` e os logins de `opencode.db`, como `.data/opencode/mjolnir-credentials.json` |
| Antigravity | `antigravity-cli/antigravity-oauth-token`, `AGENTS.md`, `skills/` |
| DSH | `AGENTS.md`, `skills/` (preparado, mas o DSH não lê skills) |
| MiniMax Code | `AGENTS.md`, `skills/` e um `config.yaml` gerado que lê `MINIMAX_API_KEY` |

A preparação segue links simbólicos: um arquivo ou diretório vinculado é copiado
com o conteúdo do alvo dele, mesmo quando o alvo está fora do diretório home do
harness. Um link cujo alvo está ausente é ignorado com um aviso, e um link que
aponta de volta para um diretório que já está sendo copiado é ignorado, de modo
que um ciclo é copiado uma única vez.

Os diretórios `skills/synced/` e `skills/.trash/` do próprio Claude Code, e o
`skills/.system/` do próprio Codex, não são copiados; consulte
[Sincronização de skills](#sincronização-de-skills).

O Mjolnir então adiciona os próprios arquivos ao diretório home preparado:

- no localhost, a skill gerenciada `mj` (consulte [Skills gerenciadas](#skills-gerenciadas));
- a réplica da memória do projeto da sessão, em `projects/`;
- para uma sessão do Claude com subagentes do Mjolnir, ou para um subagente
  Claude, o servidor MCP `mj-agents` em `.claude.json` e uma regra de permissão
  em `settings.json` para cada uma das ferramentas dele, para que o Claude nunca
  pergunte antes que um subagente entregue o relatório ou que uma sessão principal
  inicie um subagente ou espere por ele;
- para um perfil do Codex com um [arquivo de perfil](#arquivos-de-perfil-do-codex),
  esse arquivo mesclado ao `config.toml`;
- para um perfil do Codex com um provedor personalizado, o `models.json` gerado
  e a linha do `config.toml` que aponta para ele;
- para o Kimi Code em um destino que não seja esta máquina, o servidor MCP de
  histórico `mj-memory` em `mcp.json`;
- para o Muse, o perfil de permissões nas configurações dele;
- para o OpenCode sob uma política sem restrições, a configuração
  `"permission": "allow"` em `opencode.json`;
- para todas as sessões do OpenCode, regras de permissão em
  `OPENCODE_CONFIG_CONTENT` que desativam a ferramenta `execute` do OpenCode,
  para que as ferramentas `mj-agents` sejam ferramentas comuns chamadas
  `mj-agents_spawn` e assim por diante, em vez de alcançáveis apenas por
  scripts, e, a menos que a sessão use a delegação do próprio OpenCode
  (Nativos), a ferramenta `subagent` dele, e que trazem a aprovação da GitHub CLI
  e, com aprovações configuradas, desativam as ferramentas do OpenCode que nunca
  consultam as permissões dele. O OpenCode nomeia uma ferramenta como
  `<server>_<tool>`, então outro servidor pode ter o mesmo nome de uma
  ferramenta do Mjolnir; por isso, o worker nunca aprova ele mesmo as
  solicitações do OpenCode para as ferramentas do Mjolnir, e, com aprovações
  configuradas, o
  [guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir) as revisa;
- para o OpenCode com aprovações configuradas, o plugin do guardião do Mjolnir
  em `OPENCODE_CONFIG_CONTENT`, cujo hook de permissão é executado depois das
  regras do OpenCode e faz perguntar uma ação permitida que pode alcançar algo
  fora do espaço de trabalho;
- a aprovação da GitHub CLI na própria configuração do harness, com aprovações
  configuradas: `rules/mj-gh.rules` para o Codex, `config.toml` para o Kimi Code
  e o Grok Build, os prefixos de comando do muse-acp para o Muse Code e as
  concessões de projeto do agy para o Antigravity. O Claude Code recebe
  `Bash(gh:*)` nas `allowedTools` de cada solicitação de abertura de sessão, de
  modo que a concessão fica restrita à sessão e nenhum arquivo de configurações é
  editado. O OpenCode lê os documentos de configuração dele em ordem e usa a
  última regra correspondente, por isso a aprovação dele vai em
  `OPENCODE_CONFIG_CONTENT`, o documento que o Mjolnir fornece por último, onde
  uma regra posterior de um projeto ou de um perfil não pode encobri-la. As
  solicitações de permissão de `gh` do DSH são respondidas pelo worker;
- para o DSH, o `AGENTS.md` preparado no `DSH_ACP_DATA_DIR` da sessão (com
  `DSH_ACP_SYSTEM_PROMPT` limpo) e o `permission_mode` do dsh-acp a cada
  abertura de sessão: `ask` com aprovações configuradas, `allow` sob uma
  política sem restrições;
- em um contêiner ou em uma instância EC2, uma nota no arquivo de instruções
  (`AGENTS.md` ou `CLAUDE.md`) dizendo que o ambiente é descartável.

Histórico, caches, chaves SSH e GPG, dotfiles do shell, configuração de nuvem,
estado do editor e credenciais de registros de pacotes não são copiados só
porque ficam no seu diretório home de usuário. O histórico nativo do próprio
diretório home do perfil também não é copiado, e nada do que o Mjolnir adiciona
é gravado no diretório home do perfil. Um diretório home preparado isola o
estado do agente; ele não coloca em sandbox um processo local sem isolamento,
que é executado com a sua conta e pode ler todo o seu diretório home.

### Sessões de versões anteriores

As versões anteriores executavam uma sessão local do Codex, do Kimi Code ou do
Grok Build, e uma sessão do Claude Code no macOS, a partir do próprio diretório
home do perfil. Uma sessão desse tipo que ainda está aberta continua sendo
executada dali até ser suspensa e retomada, ou movida, o que a prepara como
qualquer outra. Até lá, as credenciais e as skills dela não são sincronizadas.

Essas sessões também deixaram as réplicas de memória do projeto delas em
`projects/hel-*` no diretório home do perfil. O Mjolnir não as remove: várias
instâncias do Mjolnir podem compartilhar um diretório home de perfil, e uma
instância não consegue distinguir uma sessão parada de outra instância de uma
sessão encerrada. A memória do projeto em si fica no diretório de dados do
Mjolnir, então você pode excluir manualmente um diretório `projects/hel-*`
restante depois que a sessão dele for encerrada. Em um diretório de projeto do
Claude Code, mantenha as transcrições nativas da sessão.

Os bytes das credenciais trafegam apenas em mensagens diretas do controlador
para o worker. Eles são excluídos do diário de eventos durável e dos arquivos de
recuperação. Impressões digitais e carimbos de data e hora de atualização podem
aparecer nos logs; o conteúdo das credenciais, não.

## Servidores MCP

Um servidor MCP stdio adicionado com `mj mcp add` fica disponível para todas as
sessões, e não para um único perfil de harness. É assim que uma pessoa adiciona
um servidor de terceiros, como o Context7 ou um índice de código da empresa; as
entradas colocadas em um perfil de harness chegam apenas a esse harness e nunca
aos subagentes ou aos revisores do Mjolnir.

```sh
mj mcp add context7 -- npx -y @upstash/context7-mcp
mj mcp add linear --env-from-secret LINEAR_API_KEY -- npx -y mcp-remote https://mcp.linear.app/mcp
mj mcp list
mj mcp remove context7
```

A mesma lista está nas Configurações, em **Sessões › Servidores MCP**, no
dashboard do terminal e no visualizador web, onde um servidor pode ser
adicionado, editado ou removido e salvo como qualquer outra configuração. Um
valor digitado ali nas variáveis de ambiente de um servidor é armazenado como
texto literal, e o visualizador web nunca mostra um valor literal que já guarda;
use `mj mcp add --env-from-secret` ou `--env-from-env` para armazenar uma
referência em vez disso.

A configuração fica em `[mcp.servers.<name>]` no `config.toml`, com
`command`, `args` opcional e `env` opcional. As entradas de ambiente aceitam as
mesmas formas literal, `{ from_env = "NAME" }` e `{ from_secret = "NAME" }` que
um perfil, de modo que as chaves devem ficar em `secrets.toml`, e não no arquivo
de configuração. Os nomes se limitam a letras ASCII, dígitos, `-` e `_`;
`mj-agents`, `mj-memory`, `mj-review` e `mj-util` são reservados para os
servidores do Mjolnir.

O Mjolnir passa um servidor configurado para o Codex, o DSH, o OpenCode, o Grok,
o Muse e o Antigravity por ACP, e o grava no `.claude.json` preparado ou no
`mcp.json` do Kimi para esses dois harness. Os subagentes e os filhos revisores
o recebem pela mesma configuração de inicialização. As novas sessões o recebem
automaticamente; aplique-o a uma sessão em execução com `mj restart <session>` e
a uma parada com `mj resume <session>`. O comando precisa existir no destino da
sessão, então uma sessão de contêiner ou SSH precisa do servidor instalado ali.

Um servidor configurado pertence à pessoa, e não ao Mjolnir: o Mjolnir não
adiciona nenhuma regra de aprovação para ele. O Claude e os outros harness pedem
permissão para as ferramentas dele como fariam para um servidor no perfil, e o
Antigravity não as concede. Somente as sessões no localhost recebem a skill
gerenciada `mj`, então uma sessão de contêiner não pode editar a configuração do
daemon; faça a alteração a partir de uma sessão no localhost ou no host do
daemon.

## Histórico de sessões nativas

Um harness grava o próprio registro de uma sessão, como um rollout do Codex em
`sessions/` ou uma transcrição do Claude Code em `projects/`, no diretório home
a partir do qual é executado. Para uma sessão executada pelo Mjolnir, esse é o
diretório home preparado da sessão, e não o diretório home do seu perfil, nesta
máquina como em qualquer outro destino. O Mjolnir inclui o registro nativo nos
pontos de controle da sessão e o remove junto com a sessão.

O que isso significa:

- O comando de retomada do próprio harness, como `codex resume` ou
  `claude --resume`, não lista as sessões que o Mjolnir executa. Encontre-as e
  retome-as pelo Mjolnir: as abas **Ativas**, **Suspensas** e **Arquivadas** da
  caixa de diálogo de sessões (`prefix+g`), `mj resume` ou `mj history sessions`.
- A aba **Importação** e o `mj import` leem os diretórios home dos seus perfis,
  então listam apenas as sessões que você executou fora do Mjolnir.

## Reconciliação de credenciais

O daemon reconcilia cada perfil com as sessões ativas dele mais ou menos uma vez
por minuto e pode disparar uma passagem imediata depois de uma falha de
autenticação. Cada sessão, incluindo uma nesta máquina, tem a própria cópia do
login no diretório home preparado dela. Normalmente, o diretório home do perfil
no lado do controlador é a referência e substitui as cópias mais antigas das
sessões. Se um login rotativo ficar mais recente dentro de uma sessão, essa
cópia pode se tornar a referência e depois se propagar para as sessões irmãs.
Várias sessões de um mesmo perfil guardam, portanto, cópias de uma mesma
permissão rotativa, assim como as sessões em contêiner.

Os logins do Codex, do Kimi Code e do Muse Code são atualizados antes de
expirarem, quando possível. Para o Claude, prefira o setup token de longa
duração descrito acima. Uma falha de reconciliação é exibida, e não descartada
silenciosamente.

A autenticação do GitHub é separada da autenticação dos harness. O Mjolnir lê
`GH_TOKEN`, depois `GITHUB_TOKEN` e depois `gh auth token --hostname github.com`.
Ele envia o token ativo para todas as sessões ativas não locais, incluindo as
SSH sem isolamento, para que o Git por HTTPS e o `gh` funcionem sem copiar
chaves SSH. O localhost sem isolamento é excluído.
O token do GitHub também é excluído dos pontos de controle e dos arquivos.

## Sincronização de skills

Todos os harness compatíveis, exceto o DSH, resolvem as skills gerenciadas pelo
Mjolnir a partir de `skills/` no diretório home do perfil. O Mjolnir trata a
cópia do controlador como a referência e a envia para as sessões ativas no
mesmo ciclo de reconciliação. Esse sentido é deliberado: uma sessão não pode
sobrescrever a árvore canônica de skills na sua máquina. O DSH pode carregar
skills das próprias árvores `.agents/skills`, mas o Mjolnir ainda não as
gerencia.

O Claude Code e o Codex também mantêm skills próprias em `skills/`. O Claude
Code provisiona `skills/synced/` a partir da sua conta do claude.ai e move as
skills que remove para `skills/.trash/`. O Codex grava as skills integradas dele
em `skills/.system/`. Esses diretórios pertencem ao harness, que os grava em
qualquer diretório home a partir do qual seja executado, incluindo o diretório
home de uma sessão. O Mjolnir não os prepara, não os compara nem os envia, e
nunca os substitui nem os remove em uma sessão.

A sincronização lê o `skills/` do lado do controlador da mesma forma que a
preparação da inicialização o copia. Ela segue links simbólicos, deixa de fora
um link cujo alvo está ausente e lê uma única vez um diretório que aponta de
volta para si mesmo, de modo que uma skill vinculada faz parte tanto da árvore
preparada quanto da sincronizada. Ela grava apenas no diretório home preparado
da sessão, nunca no seu próprio diretório `skills/`.

A árvore inteira viaja como um único arquivo compactado com gzip, codificado em
base64, em um único quadro de relay de 8 MiB. Os limites de tamanho se aplicam
aos tamanhos compactados:

- **1 MiB por arquivo, compactado** (`MAX_SKILLS_FILE_BYTES`). O Mjolnir mede um
  arquivo compactando-o sozinho; um arquivo de 1 MiB ou menos sempre cabe. Um
  arquivo maior que continua acima de 1 MiB depois de compactado, ou um arquivo
  que não pode ser lido, fica de fora da sincronização, e o restante da árvore
  continua sendo sincronizado. O daemon e o worker de cada sessão registram um
  aviso na primeira vez que ignoram um arquivo, com o arquivo no campo `path`:
  `skills file is <size> bytes and
  compresses to <compressed> bytes, above the 1048576 byte limit; leaving it
  out of skills sync`. As vezes seguintes são registradas apenas no nível de
  depuração. A preparação da inicialização não tem limite de tamanho de arquivo,
  então uma nova sessão começa com o arquivo; o próximo envio de uma árvore
  alterada o remove da sessão.
- **4 MiB por árvore, compactada** (`MAX_SKILLS_ARCHIVE_BYTES`), contando o
  conteúdo dos arquivos, os caminhos e alguns bytes por arquivo. O base64
  transforma 4 MiB em cerca de 5,3 MiB, o que deixa espaço no quadro para o
  restante da mensagem.
- **64 MiB por árvore, sem compactação** (`MAX_SKILLS_TREE_BYTES`). Esse limite
  impede que um arquivo compactado pequeno se expanda para mais memória do que
  um worker deveria usar. As skills reais atingem o limite compactado muito
  antes. Um único arquivo maior do que isso fica de fora sem ser lido.
- **1.024 arquivos por árvore** (`MAX_SKILLS_FILES`).

Na prática, texto se compacta bem, então skills com vários megabytes de
Markdown, HTML ou scripts cabem. Por exemplo, uma página HTML de demonstração de
2,2 MB é compactada para cerca de 300 KB. Um binário versionado, como uma
imagem, um arquivo compactado ou um arquivo de modelo, quase não se compacta,
então um desses acima de 1 MiB continua ficando de fora.

Os diretórios que um harness mantém para si não contam para esses limites. Uma
árvore acima de qualquer um dos limites de tamanho por árvore, ou com mais de
1.024 arquivos, não é cortada: a reconciliação falha para todas as sessões desse
perfil, incluindo a sincronização de credenciais, até que a árvore volte a ficar
dentro dos limites.

Uma sessão cujo worker vem de uma versão anterior aos arquivos compactados
(protocolo de relay 23) lê apenas o formato sem compactação. Até que esse worker
seja substituído no próximo momento de inatividade da sessão depois do upgrade,
o Mjolnir envia a ele a árvore sem compactação, com os limites contando os
tamanhos brutos: 1 MiB por arquivo e 4 MiB por árvore. Um arquivo acima de 1 MiB
fica de fora dessa sessão, e o aviso do daemon diz que ele está
`above the 1048576 byte limit of an uncompressed skills archive`.

### Skills gerenciadas

O Mjolnir instala a skill `mj` nas sessões do localhost. Você pode pedir ao
modelo para "configure mj with ..."; a skill explica como editar a configuração
do Mjolnir e inclui a [referência de configuração](/pt-br/configuration/).
Ela também ensina a orquestração de sessões pela CLI `mj`. Os agentes do
localhost recebem os caminhos de configuração e de dados do daemon dono, para
que os comandos deles se dirijam à mesma instância do Mjolnir.

As sessões de contêiner, SSH e EC2 não recebem essa skill da CLI do host. As
ferramentas MCP de delegação e de histórico de sessões delas trazem as próprias
instruções. Tanto a preparação da inicialização quanto a reconciliação contínua
de skills impõem essa distinção, incluindo a remoção de uma cópia mais antiga de
uma sessão isolada. O diretório `skills/mj/` é reservado: as sessões do
localhost recebem a cópia gerenciada, e as sessões isoladas a omitem, mesmo que
o perfil contenha uma cópia do usuário. O seu próprio diretório `skills/` não é
alterado.

A recuperação de sessões é fornecida pelo servidor MCP `mj-memory`:
`list_sessions`, `search_history`, `read_session`, `list_actions` e `summarize_actions`. Elas consultam o índice de sessões do
controlador nos destinos locais, de contêiner e SSH sem instalar o `sw` nem
copiar o índice para o destino. `read_session` retorna o título, a ferramenta,
o projeto, os horários de início e de fim e a contagem de mensagens da sessão
com cada página. Ela lê de trás para a frente com `tail`, filtra
`role="dialogue"` (turnos do usuário e do assistente sem resumos de
ferramentas; `search_history` também aceita esse filtro), percorre transcrições
longas com `max_message_chars` e aceita `"self"` para a sessão que faz a
chamada. O `"self"` de um subagente indica a sessão principal e o diretório de
relatórios dele, porque as transcrições dos subagentes não são indexadas. O Claude recebe essas ferramentas de histórico e mantém
as notas de projeto nativas. Os outros harness leem e gravam a réplica da
memória do projeto da sessão com as próprias ferramentas de arquivo. As
ferramentas de histórico aplicáveis são registradas de novo quando uma sessão é
retomada.

As leituras do histórico são limitadas e incluem informações de continuação. O
índice pode estar atrasado em relação às sessões ativas, e as transcrições mais
antigas podem não ter carimbos de data e hora nem a saída das ferramentas. As
consultas exigem um controlador conectado e expiram após 60 segundos. Os
arquivos locais de memória do projeto continuam utilizáveis enquanto uma
consulta ao histórico espera. As ferramentas de histórico nunca retomam nem
restauram sessões antigas.
As skills `recall` e `provenance` fornecidas pelo usuário são preservadas.

A árvore de destino é substituída atomicamente. Remover o diretório `skills/` do
lado do controlador, portanto, remove a árvore sincronizada na próxima
reconciliação bem-sucedida. Outros diretórios da lista de permissões, como os
plugins dos harness, são preparados quando uma sessão é criada, mas não fazem
parte dessa sincronização contínua de skills.

## Ambientes de execução dos harness

O Mjolnir conversa com os harness pelo Agent Client Protocol (ACP). A imagem de
agente publicada já traz a pilha de pontes compatível. Os destinos de contêiner
usam esse ambiente de execução fornecido pelo destino.

Os workers bare locais, SSH sem isolamento e EC2, por sua vez, instalam as
versões exatas fixadas pela versão do Mjolnir em
`$XDG_CACHE_HOME/mjolnir/harnesses`, ou em `$HOME/.cache/mjolnir/harnesses`
quando `XDG_CACHE_HOME` não está definida. Eles iniciam apenas o caminho
absoluto resultante — nunca um executável compatível arbitrário do `PATH`. O
DSH é a exceção e nunca é instalado; veja abaixo.

Para o Codex, o Claude e o Muse, o Mjolnir usa o Node.js 22 ou mais recente com
npm e npx quando o `PATH` da sessão já fornece essa pilha. A alternativa via npx
do DSH precisa do Node.js 24.9 ou mais recente. Caso contrário, o Mjolnir baixa
a distribuição fixada do Node.js 24.24.0 com o cliente HTTPS interno dele,
verifica a soma de verificação SHA-256 publicada e a instala em
`$XDG_CACHE_HOME/mjolnir/node` (ou `$HOME/.cache/mjolnir/node`). O diretório
`bin` gerenciado é colocado no início do PATH do harness e dos processos filhos
dele. Um destino que espelha a distribuição do Node.js pode definir
`NODEJS_ORG_MIRROR` (ou a variável compatível `NVM_NODEJS_ORG_MIRROR`) como uma
URL base HTTPS; o Mjolnir continua verificando o digest fixado.

O Kimi Code e o Grok Build são instalados a partir dos artefatos diretos de
versão por plataforma, com somas de verificação SHA-256 fixadas. O Mjolnir
inicia o adaptador `muse-acp` fixado por meio do npx e baixa o binário nativo
fixado do Muse, verificando a soma de verificação SHA-256 dele. Linux e macOS,
em x86-64 e ARM64, são compatíveis. O binário nativo do Muse mantém os próprios
termos do upstream.
O OpenCode baixa do npm o pacote fixado do OpenCode 2 para a plataforma
(`@opencode/cli-<platform>`), o mesmo pacote que o próprio instalador do
OpenCode busca, e o verifica no próprio processo. Linux e macOS, em x86-64 e
ARM64, são compatíveis. A instalação fixada desativa a atualização automática do
OpenCode para que uma sessão em execução nunca substitua o próprio binário.
O Mjolnir gerencia o `@brokkai/dsh-acp@0.8.4` no cache de harness dele e o
inclui nas imagens de sessão. Um `dsh-acp` compatível que já esteja no `PATH` do
destino pode ser reutilizado; caso contrário, o Mjolnir instala o pacote fixado.
Ele precisa do Node.js 24.9 ou mais recente. O Mjolnir reutiliza um Node.js
compatível do sistema ou fornece o Node.js 24.24.0 gerenciado dele quando
necessário. O pacote npm empacota a ponte nativa e o ambiente de execução
fixado do DSH. Linux e macOS, em x86-64 e ARM64, são compatíveis. No Linux, é
necessária a glibc 2.34 ou mais recente, portanto distribuições musl como a
Alpine não conseguem executá-lo.
O Mjolnir informa um pré-requisito ausente e deixa o worker existente como está;
ele não invoca o sudo nem um gerenciador de pacotes do sistema.

As instalações são endereçadas por conteúdo e compartilhadas entre as sessões
do mesmo usuário remoto. Um acerto no cache faz apenas verificações locais do
manifesto e do executável. Os upgrades preparam uma nova versão antes de
substituir um worker inativo. As versões antigas continuam reservadas durante
toda a vida do processo ACP — incluindo turnos ocupados que duram horas — e só
passam pela coleta de lixo depois que o último usuário termina. Para imagens de
contêiner personalizadas, consulte [Imagens personalizadas](/pt-br/custom-images/).

## Painel Perfis

O dashboard pede a cada perfil configurado a capacidade atual e atualiza os
perfis de forma independente, para que um provedor lento não atrase os outros.
Pressione `prefix+shift+r` para atualizar Destinos e Perfis imediatamente.

O título do painel, `Profiles ▾`, abre um pequeno menu. Clique nele ou pressione
`.` enquanto o painel estiver em foco. **Atualizar** executa a mesma atualização
que `prefix+shift+r`, e **Configurações…** abre a página Perfis de agente das
Configurações.

| Harness | Fonte de cota mostrada pelo Mjolnir |
| --- | --- |
| Codex | Janelas de uso e horários de redefinição do provedor. Para um provedor personalizado, as próprias janelas do provedor, quando ele as publica. |
| Claude Code | Janelas de assinatura de cinco horas e semanal, quando informadas. |
| Kimi Code | Janelas de uso retornadas pelo serviço Kimi configurado. |
| Grok Build | A extensão de cobrança ACP do harness. |
| Muse Code | Janelas de uso da assinatura nativa e horários de redefinição, quando informados. O próprio daemon atualiza o login do Muse, então a leitura não depende de o Muse ter sido executado. |
| OpenCode | Nenhum endpoint de cota publicado; o perfil mostra uma leitura indisponível. |
| DSH | Nenhum endpoint de cota; a DeepSeek cobra por uso, então o perfil mostra `API`. |
| MiniMax Code | Janelas de uso do M Plan, lidas com a `MINIMAX_API_KEY` do perfil. |

`mj quota` exibe as mesmas leituras no shell (`--refresh` sonda de novo; `--json` para scripts). Quando uma sessão para porque o perfil dela ficou sem cota, o Mjolnir calcula o horário de redefinição e retoma a sessão nesse momento, a menos que o Jev esteja desativado ([Sessões](/pt-br/sessions/)). Você também pode mover a sessão para outro perfil com cota restante.

Um perfil do Codex em um provedor que não publica nenhum endpoint de cota e um
perfil do DSH mostram `API` em vez de uma janela, porque são cobrados por uso.
Uma leitura indisponível é exibida como um erro para esse perfil; ela não faz o
perfil desaparecer. A cota é informativa, e não um agendador de controle de admissão. A criação de sessões continua sendo uma decisão sua.

O Mjolnir pode usar um perfil disponível no momento, que não seja do Claude,
para trabalho utilitário interno, como a compactação de transcrições, quando
apropriado. Ele não move silenciosamente a sessão de código principal para
outro perfil.

## Adaptadores do Muse

O Muse Code pode ser executado por qualquer um dos dois adaptadores ACP, para
que os dois possam ser comparados na mesma conta e na mesma máquina:

```toml
[profiles.muse-bridge]
kind = "muse"
home = "/home/me/.config/muse"

[profiles.muse-native]
kind = "muse-native"
home = "/home/me/.config/muse"
```

Os dois kinds leem os mesmos `auth.json`, `settings.json`, `trust.json`,
`AGENTS.md`, skills e histórico de sessões em `.data/muse`, de modo que os
mesmos arquivos de sessão nativos ficam disponíveis para qualquer um dos
perfis. A detecção automática adiciona apenas o perfil `muse`, porque os dois
kinds executam o mesmo executável `muse`. Adicione explicitamente um perfil
`muse-native`.

Uma sessão `muse-native` inicia `muse acp --trust-workspace`, para que o
`AGENTS.md` e as regras do projeto sejam carregados. O Mjolnir grava as próprias
instruções de sessão no `AGENTS.md` do diretório home preparado, que o Muse lê
como regras do usuário. Em um destino que mantém as aprovações configuradas, a
sessão usa o próprio modo e o juiz de aprovações do Muse. Em um destino isolado,
o Mjolnir seleciona o modo `allowAll` e inicia o host com `--disable-sandbox`,
de modo que não resta nenhuma aprovação nem sandbox; este adaptador aceita
raízes adicionais de espaço de trabalho por ACP.

## Limitações dos harness

O Muse oferece suporte a chat com streaming e ferramentas, imagens, seletores de
modelo e de esforço, perguntas de aprovação, cancelamento e retomada nativa.
`/plan` e `/implement` alternam o modo Plan do muse-acp, que move a sessão para
um host do Muse que não consegue gravar arquivos nem executar comandos de shell;
a aprovação do plano chega como texto no chat, e não como uma caixa de diálogo
de escolha.

O Muse decide o perfil de permissões de uma sessão a partir do arquivo de
configurações dele, então o Mjolnir o grava nas configurações preparadas do
Muse. Com as aprovações do guardião, ele prepara `:ask-me`, mantém a sandbox do
Muse ativada (removendo `--disable-sandbox` do `MUSE_SERVE_ARGS` de um perfil),
seleciona as aprovações `promptUnmatched` e ativa a revisão automática do
muse-acp para todas as sessões: um segundo modelo do Muse, somente leitura,
revisa cada solicitação de aprovação com uma política de segurança no estilo do
Codex, e uma revisão com falha ou inutilizável nega a ação. O perfil
`:auto-review` do próprio Muse nunca é preparado, porque o `muse serve` o recusa.
As sessões sem restrições também preparam `:ask-me`, mas selecionam as
aprovações `allowAll` com a revisão automática desativada e desativam apenas a
sandbox (`--disable-sandbox`), de modo que são executadas sem verificações de
permissão, como o OpenCode.

O adaptador `muse` aceita uma única raiz de espaço de trabalho, sem diretórios
anexados. `muse-native` aceita raízes adicionais de espaço de trabalho por ACP.
A importação nativa e a restauração de pontos de controle podem realocar o
espaço de trabalho do Muse mantendo a identidade da sessão. Os arquivos incluem
a sessão selecionada e os fluxos filhos dela, e não outras sessões nem
credenciais. As sessões externas do Muse normalmente vêm de
`~/.local/share/muse/sessions` (`XDG_DATA_HOME/muse/sessions` quando definida);
o mj as restaura no diretório de dados isolado do perfil de destino.

O Muse sem restrições lê e grava diretamente os arquivos de memória do projeto
da sessão porque a sandbox dele está desativada; com as aprovações do guardião,
as gravações fora do espaço de trabalho vão para a revisão automática. Ele
recebe as ferramentas MCP de histórico de sessões e de revisão do Mjolnir
por meio do muse-acp 0.8.0 ou mais recente com o Muse Code 1.3.0 ou mais
recente. O Mjolnir prepara essas ferramentas sob demanda nos destinos
gerenciados e nos contêineres do daemon.
Uma sessão cujo ambiente de execução do Muse não aceita servidores MCP, como uma
em um contêiner criado a partir de uma imagem mais antiga, continua sem essas
ferramentas e informa isso; suspenda-a e retome-a depois que a imagem for atualizada. Um revisor do Muse precisa das ferramentas MCP de revisão dele, então não é iniciado
sem elas. O Muse Spark também pode fornecer inferência utilitária para os
resumos de transição entre harness; consulte
[Durabilidade e recuperação](/pt-br/durability/).

- Kimi Code, OpenCode e DSH não têm um modo próprio de aprovações do guardião;
  nos destinos sem isolamento, o [guardião do Mjolnir](/pt-br/security/#o-guardião-do-mjolnir)
  revisa as solicitações de ferramentas deles. Ele não é uma sandbox, então
  prefira um [destino de contêiner](/pt-br/containers/) isolado ou o EC2 para
  trabalho não confiável.
- O OpenCode conversa com provedores de terceiros pelo próprio gateway, por isso
  não publica nenhum endpoint de cota, e o perfil dele mostra a cota como
  indisponível. Ele lê as regras de permissão de `opencode.json`; com aprovações
  configuradas, o hook do guardião do Mjolnir também se aplica. O Mjolnir indexa
  e importa sessões do banco de dados SQLite do OpenCode; uma sessão JSON legada
  só pode ser importada depois que o OpenCode a migrar para SQLite. O OpenCode
  nunca atende à delegação nem à inferência utilitária do Mjolnir.
- O DSH não tem sandbox: os comandos são executados diretamente no host, e
  apenas as ferramentas de arquivo dele ficam confinadas às raízes do espaço de
  trabalho. Com aprovações configuradas, o Mjolnir seleciona o `permission_mode`
  `ask` do dsh-acp a cada abertura de sessão, de modo que cada gravação, comando
  e chamada de ferramenta MCP pede permissão, exceto as chamadas às ferramentas
  `mj-agents` e `mj-memory` do próprio Mjolnir, que o worker aprova sem
  perguntar, como fazem as sessões do Claude e do Codex; uma política sem
  restrições seleciona `allow`. A alternância de Plan muda o dsh-acp para o modo
  `plan` dele e de volta para o modo `agent`. O DSH aceita várias raízes de
  espaço de trabalho e diretórios anexados. Os pontos de controle guardam o
  `sessions/<id>.json` da sessão, e uma restauração em outro caminho de espaço de
  trabalho reescreve o diretório de trabalho do registro para que a sessão seja
  retomada. Os históricos nativos do DSH e os registros de sessão do dsh-acp
  podem ser pesquisados, e os registros do dsh-acp podem ser importados. Os
  registros do armazenamento da CLI do DSH não podem ser importados. Uma sessão
  do DSH pode usar os subagentes do Mjolnir, e um perfil do DSH pode executá-los: ele lê a política de delegação
  do `AGENTS.md` preparado e recebe as ferramentas `mj-agents` por ACP.
  O DSH também tem subagentes próprios, por isso Nativos é oferecido. O Mjolnir
  prepara um patch no diretório home do DSH que omite os plugins de delegação
  nativos do DSH, a menos que a sessão mantenha Nativos, para que um filho do
  Mjolnir não se confunda com o agente raiz do DSH.
  Ele fornece inferência utilitária da família DeepSeek
  com o modelo flash dele somente quando a URL base dele é o próprio
  `api.deepseek.com` da DeepSeek e a chave dele está definida.
- Uma ponte personalizada precisa falar a versão e os recursos do ACP que o
  Mjolnir espera.
- Um diretório home de perfil tem escopo de conta. Não aponte dois perfis para o
  mesmo diretório home esperando que eles representem contas diferentes.
- O `environment` do perfil é armazenado como texto simples em `config.toml`;
  não o use como um armazenamento geral de segredos.

Continue com [Ciclo de vida das sessões](/pt-br/sessions/) para ver como as
escolhas de perfil, modelo, esforço, modo de planejamento e retomada interagem.
