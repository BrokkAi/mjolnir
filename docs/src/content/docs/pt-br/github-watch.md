---
title: GitHub Watch
description: Acompanhar automaticamente as issues e os pull requests criados ou comentados pelas sessões do Mjolnir.
sourceHash: "0c347fb4ed2b"
---

O GitHub Watch é um serviço do daemon que inscreve automaticamente as sessões de nível superior e as sessões orquestradoras nas issues e nos pull requests do GitHub que elas criam, comentam ou revisam, e entrega a atividade posterior pela caixa de correio durável da sessão. Quando um subagente worker cria, comenta ou revisa uma issue ou um pull request, a inscrição é vinculada à sessão orquestradora ou de nível superior que é dona dele, e não ao worker. Os cursores de repositório, as inscrições, os cursores de varredura de ferramentas e as chaves de eventos são armazenados no SQLite, portanto a consulta periódica continua entre reinicializações do daemon sem recomeçar do zero.

O GitHub Watch não usa o Jev nem nenhum classificador de relevância local ou hospedado, portanto funciona independentemente de `[jev] enabled`.

## Configurar o GitHub Watch

As configurações ficam em `config.toml`, na seção `[github.watch]`:

```toml
[github.watch]
enabled = true
interval_seconds = 60
api_base = "https://api.github.com"
```

`enabled` tem o padrão `true` e controla o GitHub Watch diretamente. `interval_seconds` tem o padrão de 60 segundos; o daemon impõe um intervalo entre 10 segundos e uma hora. `api_base` tem como padrão a URL da API REST do GitHub e normalmente não precisa ser alterado. As chaves descontinuadas `local_inference` e `use_gpu` de configurações anteriores ainda são aceitas ao carregar e removidas ao salvar.

O daemon examina as chamadas de ferramenta concluídas das sessões em busca de ações de criação, comentário e revisão no GitHub (`gh`, `gh api`, `curl` e ferramentas MCP do GitHub), bem como de scripts opacos que imprimem URLs de issues e pull requests recém-criados (associados comparando o horário de criação do item com a janela da chamada de ferramenta), incluindo ações sobre repositórios fora da cópia de trabalho da sessão. As inscrições podem cobrir várias sessões na mesma issue ou no mesmo pull request, começando no horário de criação para as sessões que criaram o item e no horário de início da ferramenta para as que comentaram, de modo que a discussão anterior à inscrição não é reproduzida. A atividade acompanhada inclui comentários em issues e pull requests, revisões e comentários de revisão, e mudanças no ciclo de vida dos pull requests, como merge, fechamento ou reabertura. A entrega pela caixa de correio é durável: ela desperta as sessões ociosas ou, para sessões ocupadas, entrega em um hook compatível do harness em vez de interromper uma chamada de ferramenta em andamento.

Ao criar a sessão, use `mj new --no-github-events` ou a opção **Sem eventos do GitHub** para manter essa sessão fora da entrega de eventos do GitHub. Os subagentes do Mjolnir dela herdam essa exclusão. Essa configuração é separada das credenciais do GitHub: uma sessão excluída não se torna destinatária de entregas mesmo que tenha um token. Consulte a [referência da CLI](/pt-br/cli-reference/) e a [referência da API](/pt-br/api-reference/) para ver as opções de criação.

O GitHub Watch resolve as credenciais do repositório acompanhado. Um [GitHub App](/pt-br/github-app/) configurado emite um token de instalação restrito ao repositório em questão. Como alternativa, `[github] session_token_path` aponta para um arquivo de PAT no host controlador e substitui os tokens do App. Quando nenhum dos dois está configurado (ou quando o App não está instalado em um repositório externo), o Mjolnir recorre a `GH_TOKEN`, `GITHUB_TOKEN` ou `gh auth token` do ambiente do controlador. As credenciais do GitHub permitem que o observador acesse os repositórios; elas não ativam nem desativam o Watch. Consulte [Configuração do GitHub App](/pt-br/github-app/) para o escopo e a configuração dos tokens.

## O que o agente recebe

Quando uma sessão cria, comenta ou revisa uma issue ou um pull request, a atividade posterior nesse item é colocada na fila da sessão inscrita (e ignorada para as ações da própria sessão, com base nos IDs de eventos de comentário/revisão registrados e nas janelas dos turnos). O evento informa ao agente o repositório e a identidade do item, a alteração ou o comentário e o autor, quando disponível. O Mjolnir fornece o evento como contexto adicional em um hook pós-ferramenta compatível ou desperta uma sessão ociosa; ele não envia um novo prompt no meio de uma chamada de ferramenta. Executar `/clear` remove as inscrições ativas do GitHub dessa sessão.

Se nenhum evento aparecer, verifique se o daemon está em execução, se `[github.watch].enabled` é true e se a sessão não foi criada com `--no-github-events`. Confirme que o daemon consegue se autenticar no repositório acompanhado. Depois de ativar uma configuração ou alterar as credenciais, aguarde a próxima execução da consulta periódica. O intervalo padrão é de um minuto.

Você pode inspecionar a conversa da sessão e a resposta do agente para ver se o evento foi usado. A caixa de correio é durável, portanto um evento pode estar aguardando o próximo hook compatível em vez de ter se perdido. A autenticação no GitHub e as permissões de repositório são tratadas em [Configuração do GitHub App](/pt-br/github-app/). Para o diagnóstico geral, consulte [Solução de problemas](/pt-br/troubleshooting/).

## Privacidade e fluxo de dados

O GitHub Watch consulta periodicamente a API do GitHub configurada (`api_base`) usando as credenciais do GitHub do daemon; quando um [GitHub App](/pt-br/github-app/) está configurado, a busca da instalação e a emissão de tokens também contatam `https://api.github.com`. Nenhum texto de item do GitHub nem conversa de sessão é enviado ao Jev ou ao GLiDE. Desative `[github.watch].enabled` para parar a consulta periódica de eventos do GitHub. Consulte [Segurança](/pt-br/security/) para a tabela completa de fluxo de dados e [Configuração](/pt-br/configuration/) para a referência das configurações.

As sessões podem chamar a ferramenta `gh_subscribe` do `mj-util` para acompanhar uma issue ou um pull request existente. Passe a ela uma URL do GitHub, `owner/repo#number` ou `#number` quando a sessão tem um único repositório GitHub. Os comentários, as revisões e as mudanças de estado de pull requests futuros chegam como notificações do GitHub Watch.

## Inscrever-se em uma pesquisa

`gh_subscribe` também aceita uma `query` em vez de um `target`: um texto de pesquisa de issues do GitHub, como `repo:owner/name is:issue label:bug crash`, ou uma URL de pesquisa copiada do navegador (`https://github.com/owner/repo/issues?q=...` ou `/pulls?q=...`). A sessão é notificada uma vez para cada issue ou pull request criado depois da inscrição, na primeira vez que o Mjolnir vê que ele corresponde à pesquisa. Um item que não corresponde quando é aberto, mas recebe um rótulo correspondente pouco depois, é informado nesse momento. Com `follow: true`, cada item informado também é acompanhado quanto a comentários, como acontece com `target`.

A ferramenta retorna um id de inscrição, como `ghq-1`, e uma leitura da consulta em inglês simples. `gh_subscriptions` lista as inscrições em consultas da sessão, e `gh_unsubscribe` cancela uma delas. Uma inscrição em consulta dura até ser cancelada, até a sessão ser limpa com `/clear` ou até a sessão ser excluída.

Limites:

- Uma consulta cobre um dos repositórios GitHub da própria sessão (os do projeto dela). Uma consulta que nomeia outro repositório é recusada com a lista dos repositórios que a sessão tem; inicie uma sessão nesse repositório para acompanhá-lo. Assim como as inscrições em itens, uma inscrição em consulta não é removida quando os repositórios da sessão mudam (acompanhado em #1858).
- Uma sessão iniciada com `--no-github-credentials` não pode se inscrever em consultas, porque o feed é lido com as credenciais do próprio Mjolnir; `gh_subscribe(target)` continua funcionando para itens públicos.
- Os itens que já existiam quando você se inscreveu nunca são informados, mesmo que depois recebam um rótulo correspondente ou sejam editados. Somente os itens criados após a inscrição são informados. Os registros de data e hora do GitHub têm precisão de um segundo, portanto uma issue aberta no mesmo segundo da inscrição pode ser informada. O ponto de corte é definido quando a inscrição é salva: o mais recente entre o horário atual e a posição do feed do repositório, de modo que um repositório que o observador não lê há algum tempo não informa itens que já existiam.
- A correspondência usa o feed de issues do repositório, que o observador já lê com as credenciais da sessão, portanto não consome solicitações da API de pesquisa e não faz nenhuma solicitação quando você se inscreve.
- Termos compatíveis: `repo:`, `is:issue`, `is:pr`, `is:open`, `is:closed`, `type:`, `state:`, `author:`, `-author:` (`app/<name>` corresponde ao login de bot `<name>[bot]`), `assignee:`, `-assignee:`, `no:assignee`, `label:` (repita para exigir todos os rótulos ou separe por vírgulas para aceitar qualquer um), `-label:`, `no:label`, `in:title`, `in:body`, e palavras simples ou frases entre aspas, que precisam aparecer como palavras inteiras no título ou no corpo. Outros termos de pesquisa do GitHub, `OR`, parênteses e correspondência de texto em comentários são recusados com uma mensagem que nomeia o termo.
