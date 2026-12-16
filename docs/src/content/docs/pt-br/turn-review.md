---
title: Revisão de código
description: Configurar revisores e revisar o trabalho com commit antes do push.
sourceHash: "37148dfb2846"
---

O Mjolnir revisa o trabalho com commit antes do push sempre que há revisores configurados. Um revisor é executado como uma sessão filha oculta e usa o modelo e o esforço selecionados para a posição de revisor dele. Abra **Revisores** na borda inferior do prompt para ler a conversa dele.

## Configurar os revisores

**Configurações → Revisão de código** seleciona até três linhas de revisores. Cada linha tem um modelo e um esforço. **Configurar automaticamente** preenche as linhas com modelos oferecidos pelos perfis ativados. No momento da revisão, o Mjolnir escolhe um perfil ativado que ofereça o modelo e o esforço de cada linha.

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "xhigh"
```

Uma lista vazia significa que nenhum revisor está configurado. Pressione **Configurar automaticamente** em Configurações → Revisão de código para escolher os revisores. Ele escolhe a primeira combinação disponível: Terra, Sol e Haiku; Terra e Sol; três Haiku; dois DeepSeek Flash; Grok; ou Kimi K3.1 ou mais recente. Ele usa o modelo anunciado mais recente de cada família. Se nenhuma combinação estiver disponível, escolha os revisores em **Configurações → Revisão de código**. Uma escolha de `--reviewer` no nível da sessão ativa a revisão, a menos que essa sessão use `--review off`.

As antigas chaves de configuração `count`, `profile`, `model`, `effort`, `tier`, `trigger` e `enabled` continuam legíveis; `trigger` e `enabled` são descartadas quando as configurações são salvas. Uma configuração existente sem `[review]`, ou uma tabela `[review]` sem `reviewers` e `model`, mantém a antiga seleção Auto. O daemon salva as linhas de revisores depois que a descoberta de recursos é bem-sucedida; se a descoberta falhar, ele tenta novamente. Outros salvamentos de configurações preservam essa seleção pendente. Uma configuração nova começa sem revisores. Um `reviewers = []` explícito continua vazio.

### Resumo de relações

Um redator de resumo é uma etapa extra opcional antes de os revisores começarem. Ele fica desativado, a menos que você o ative em `config.toml`:

```toml
[review]
brief_writer = { enabled = true, model = "gpt-6.1-sol", effort = "high" }
```

Com o redator ativado, uma sessão oculta de redação lê a alteração e o restante do repositório e depois devolve uma lista curta de relações entre o código alterado e o que está ao redor dele: quem o chama, o que mais lê ou grava o mesmo estado e quais outros caminhos chegam até ele. Cada item traz âncoras `file:line`. O prompt de cada revisor passa então a incluir a lista sob “Relations computed from the repository”, rotulada como relações e não como achados. `model` é obrigatório enquanto o redator está ativado e é resolvido para um perfil ativado, como o modelo de um revisor.

O redator nunca bloqueia uma revisão. Se ele não conseguir iniciar, terminar sem devolver o resultado ou for cancelado junto com a revisão, os revisores começam sem o resumo, e quem solicitou vê um aviso informando isso. O uso do redator é contabilizado na sessão solicitante, como o de um revisor, e a sessão é encerrada quando o redator termina. A escolha de `--reviewer` da própria sessão não altera o redator.

O redator vem desativado por padrão porque o efeito dele depende da base de código. Nos bugs do próprio Mjolnir cuja causa está fora do código alterado, um redator GPT-6.1 Sol/high elevou a taxa de detecção dos revisores GPT-6.1 Terra/high de cerca de 20% para cerca de 56%. Em outra grande base de código Rust, ele reduziu essa taxa de 17,6% para 7,8%, porque os resumos dele geralmente deixavam de fora a relação que importava. Nas alterações comuns dessa base, ele não reduziu os achados confirmados pelos revisores. Um resumo escrito pelo Terra trouxe muito menos desse ganho do que um escrito pelo Sol, portanto use um modelo da classe Sol para o redator. Um resumo Sol/high custa cerca de $0,20 nos preços da API e acrescenta o tempo de execução do redator antes de os revisores começarem. As medições estão nas notas de avaliação de revisão do repositório.

### Configurações por sessão

`mj new` e `mj import <harness>` aceitam `--review off|push` e `--reviewer MODEL[:EFFORT]`, que pode ser repetido (até três vezes). `--review off` desativa a revisão para essa sessão. `--review push` a ativa. `--review turn` é recusado. Uma escolha de revisor no nível da sessão substitui a lista global de revisores. O `review.mode` da API aceita `off` ou `push`; `turn` é recusado.

A revisão exige uma cópia de trabalho Git com commit. As alterações rastreadas precisam receber commit antes da revisão; os arquivos não rastreados são ignorados.

## Pausas para consultar o design

O Mjolnir pausa as revisões de uma árvore de trabalho após três revisões completas consecutivas com achados e a cada duas revisões desse tipo após cada consulta (rodadas 3, 5, 7… em uma sequência nova). Revisões incompletas ou com falha não contam. O agente congela as edições, examina os achados recorrentes e propõe um cartão de decisão de consulta de revisão com opções concretas, as vantagens e desvantagens de cada uma, evidências e uma recomendação. Ele pode continuar trabalhos independentes enquanto você decide. A sua resposta desbloqueia essa raiz e essa rodada e chega ao agente pela caixa de correio durável. Se as opções mudarem, o agente pode retirar o cartão e propor outro; o bloqueio continua em pausa. As sessões de nível superior são desbloqueadas pelo cartão de consulta. Os subagentes com `handback` se reportam à sessão principal; os outros subagentes aguardam uma resposta direta do usuário.

Em uma consulta de revisão, **Perguntar (manter pausa)** envia sua resposta rápida como pergunta e mantém o cartão aberto. O agente pode adicionar a resposta ao cartão. No terminal, Alt+k pergunta mesmo com uma opção destacada. **Orientar e retomar** envia uma instrução e libera a revisão. Enter confirma a opção destacada no terminal ou, sem opção destacada, envia sua resposta e retoma a revisão.

## Solicitar uma revisão

As sessões do Claude Code, Codex, DSH, Kimi Code e Antigravity recebem a ferramenta `request_review` do servidor MCP separado `mj-review`. Quando a revisão está ativada para uma sessão principal, esses harness também recebem a barreira de push. O agente faz commit do trabalho e chama a ferramenta antes do push. Sem argumentos, ela revisa o repositório que contém o diretório de trabalho da sessão. `request_review(paths)` revisa as árvores de trabalho indicadas juntas, em uma única revisão, por exemplo uma alteração que abrange dois repositórios. Uma sessão pode ter várias revisões abertas ao mesmo tempo quando elas cobrem árvores de trabalho diferentes: pedir a revisão da árvore de trabalho `c` enquanto a árvore de trabalho `a` está em revisão inicia uma segunda revisão, e cada uma entrega o próprio veredito. Uma solicitação que nomeia uma árvore de trabalho já coberta por uma revisão aberta é recusada, e a recusa diz para solicitar agora as árvores de trabalho livres ou aguardar esse veredito. Uma sessão cujo worker é anterior à revisão simultânea mantém uma revisão aberta por vez. `/review` no Prompt, `mj review start` e `POST /review` também iniciam uma revisão de push do trabalho com commit. O veredito chega como uma mensagem para o agente. Se uma revisão não puder iniciar, quem a solicitou vê o motivo. `mj review status` mostra a revisão aberta e o veredito.

Para `/review`, `mj review start` e `POST /review`, a revisão sempre usa a branch padrão. Em uma branch de feature empilhada sobre uma branch publicada no mesmo remoto, `request_review` usa por padrão `base: "auto"` e revisa os commits acima desse pré-requisito. Use `base: "default"` para revisar em relação à branch padrão antes de fazer push de uma branch empilhada diretamente para ela. A detecção de base empilhada e as isenções de merge remoto para branches de feature exigem `refs/remotes/<remote>/HEAD`; se ele não existir, execute `git remote set-head <remote> --auto`.

Os revisores leem a alteração inteira a partir da base da revisão dela. Eles não recebem achados anteriores em uma passagem corretiva. Um veredito com achados diz ao agente para tratar os achados e solicitar a revisão novamente.

A revisão começa a partir do último commit revisado sem achados quando esse commit está no histórico atual e não é mais antigo que a base de comparação selecionada. Caso contrário, ela começa a partir dessa base, normalmente a base de merge com a branch padrão ou o pré-requisito publicado de uma branch empilhada. Se o agente fizer merge de commits mais novos da branch padrão ou do pré-requisito publicado no trabalho revisado, a revisão cobre apenas as resoluções de conflito e as edições posteriores.

Uma revisão limpa avança a base da revisão. Ela registra a árvore revisada em `refs/mj/reviewed/<tree>`, ou em `refs/mj/reviewed-stacked/<remote>/<tree>` para uma revisão empilhada. Uma revisão empilhada permite fazer push para uma branch de feature, mas não autoriza um push direto para a branch padrão. A ref acompanha o repositório pelos pontos de controle do Mjolnir.

## Exceções e base da revisão

A ferramenta `override_review` recebe pares de achados e motivos para os achados que o agente não vai corrigir. Com mais de um veredito pendente, `path` nomeia uma árvore de trabalho coberta pelo veredito; com apenas um pendente, ele pode ser omitido. O agente deve registrá-los antes de fazer commit de outras correções. A exceção permite fazer push exatamente dos commits revisados, mas não move a base da revisão. O Mjolnir registra as árvores com exceção em `refs/mj/overridden/<tree>`, ou em `refs/mj/overridden-stacked/<remote>/<tree>` para uma revisão empilhada, e diz aos revisores seguintes para não informar novamente os achados recusados. Uma revisão limpa ou a integração na branch remota padrão limpa a lista de recusados.

Registre todos os achados recusados em uma chamada. Você pode editar arquivos rastreados e prepará-los para o commit. A exceção verifica a árvore do commit HEAD. Um commit que altera essa árvore requer outra revisão. Workers antigos podem exigir uma árvore de trabalho limpa até a atualização.

`set_baseline(commit, path?)` move a base da revisão até um commit cuja árvore foi revisada ou recebeu exceção. As revisões seguintes começam depois desse commit. Isso zera o contador de rodadas e preserva os achados recusados. As ferramentas `request_review`, `override_review` e `set_baseline` são fornecidas pelo `mj-review`.

O hook pre-push aceita as árvores registradas em `refs/mj/reviewed/` ou `refs/mj/overridden/`. Para branches de feature, ele também aceita as refs empilhadas correspondentes e um commit já publicado do mesmo remoto, quando o push preserva o histórico do destino do push. Ele também permite alterações simples de documentação sem revisão: arquivos `.md`, `.markdown`, `.rst`, `.adoc` e `.asciidoc` em `docs/`, `doc/` ou `.agents/plans/`, incluindo diretórios de documentação aninhados. Arquivos nesses formatos com os prefixos de nome convencionais `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG`, `NEWS`, `CONTRIBUTING`, `CODE_OF_CONDUCT` ou `SECURITY` também se qualificam, assim como os arquivos sem extensão `README`, `LICENSE`, `COPYING`, `AUTHORS`, `CONTRIBUTORS`, `CHANGELOG` e `NEWS` na raiz. O Markdown em outros lugares continua sujeito à barreira porque os aplicativos podem incorporá-lo como prompts ou políticas em tempo de execução. Executáveis, links simbólicos, arquivos binários, scripts, configuração, lockfiles e MDX ainda exigem revisão. Arquivos conhecidos de instruções de agentes, como `AGENTS.md`, `CLAUDE.md`, `GEMINI.md` e `SKILL.md`, arquivos Markdown de prompts e instruções, Markdown diretamente em `.agents` (incluindo `PLANS.md`) e arquivos em `.agents/skills`, `.github`, `.claude`, `.codex`, `.gemini`, `.cursor` e `.opencode` continuam sujeitos à revisão.

A isenção de documentação compara a árvore inteira enviada com o commit anterior do destino do push ou com um ancestral revisado que inclua o histórico desse destino. Para uma branch nova, um ancestral publicado registrado localmente no mesmo remoto também pode fornecer o ponto de comparação quando a URL de fetch corresponde ao destino do push. O hook usa esse histórico local sem outra solicitação de rede. Um commit de documentação sobre código não revisado não se qualifica. Um repositório novo que contém apenas documentação também se qualifica. Os hooks pre-push existentes do usuário continuam sendo executados nos pushes isentos, e as isenções não marcam as árvores como revisadas. Um merge da branch padrão não exige revisar alterações já cobertas pela base da revisão anterior.

O hook também permite o push de um merge comum de dois pais entre trabalho revisado ou com exceção e o histórico upstream, quando o Git consegue reproduzir a árvore mesclada inteira sem conflito. O primeiro pai precisa descender de um commit registrado em uma ref aplicável de revisão ou de exceção que o segundo pai não contenha, e exatamente um desses pontos precisa restar depois de descartar aqueles aos quais outro ponto leva. O segundo pai precisa ser a ponta atual do destino do push, histórico de uma branch publicada no mesmo remoto quando se faz push de uma branch de feature, ou histórico da branch padrão do remoto (`refs/remotes/<remote>/HEAD`, `main` ou `master`) vindo de uma URL de fetch que corresponde à URL de push. Uma atualização também precisa manter o histórico existente do destino do push. Uma resolução de conflito, uma edição extra, uma mudança de modo, uma alteração não revisada entre esse ponto e o merge, um merge octopus ou dois pontos independentes revisados ou com exceção ainda exigem revisão. `set_baseline` não é necessário antes de um merge sem conflitos sobre um commit com exceção. O próprio commit de merge não é marcado como revisado nem com exceção, portanto os merges upstream seguintes continuam começando a partir desse ponto.

## Acompanhar uma revisão

A conversa principal e o prompt dela continuam disponíveis enquanto os revisores trabalham. Um status curto aparece acima do prompt. Abra **Revisores** para inspecionar as sessões dos revisores no espaço de trabalho virtual; feche o espaço de trabalho ou pressione Escape na lista Sessões para voltar. A interface web funciona da mesma forma: **Revisores · n**, com o número de revisores ainda abertos, fica ao lado de **Subagentes · n** assim que uma sessão tem algum revisor, e abre a mesma lista filtrada para os revisores. **Subagentes** lista apenas as outras sessões filhas.

Uma revisão limpa avança automaticamente o limite revisado. Os achados chegam como uma mensagem para o agente principal, e uma revisão com falha informa o motivo. `mj review status` mostra o estado atual e o veredito. `mj review show` lê uma revisão concluída depois que ela é encerrada, incluindo o modelo, o esforço, o perfil, o relatório de devolução completo, o veredito e o uso de cada revisor. As sessões dos revisores são destruídas quando o papel delas termina; a saída da revisão não depende delas e continua legível com `mj review show --session <id> [--review <id>]` e `GET /sessions/{id}/reviews`.

## Comportamento no ciclo de vida

As novas sessões principais elegíveis capturam uma base da revisão mesmo quando a revisão automática está desativada. Uma sessão é elegível quando um perfil ativado pode atender às escolhas de revisão. Uma sessão iniciada sem base da revisão precisa ser retomada ou reiniciada depois que um revisor elegível for configurado. As sessões filhas não capturam bases de revisão independentes.

Suspender uma sessão enquanto uma revisão está aberta preserva o resultado dela para referência. O worker do revisor não pode continuar depois que o destino é destruído. Uma revisão posterior inicia uma nova sessão filha de revisor.

Enquanto uma revisão está sendo preparada ou em execução, o Mjolnir não inicia nenhuma cópia de recuperação nem upgrade do worker para essa sessão; uma cópia que já esteja em execução quando a revisão começa é concluída primeiro. As cópias e os upgrades adiados começam assim que a revisão é encerrada.

Se o Mjolnir reiniciar durante uma revisão, os workers dos revisores continuam em execução. O daemon substituto restaura o destino capturado, as sessões dos revisores e os resultados concluídos e depois continua o grupo. Um resultado repetido não duplica os achados nem aprova a árvore duas vezes. As revisões interrompidas antes que o grupo delas pudesse ser salvo continuam sem revisão, em vez de avançar a cobertura.

O tráfego de revisão é cobrado pelo perfil de revisor selecionado. Um ID de perfil diferente ainda pode compartilhar limites no nível da conta com o perfil principal. Consulte a [configuração](/pt-br/configuration/#revisão-automática-review) para detalhes do esquema.
