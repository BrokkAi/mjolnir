---
title: Credenciais do GitHub App
description: Configurar tokens de instalação do GitHub App mantidos pelo controlador para as sessões do Mjolnir e para a CI.
sourceHash: "2028723da505"
---

O Mjolnir pode emitir tokens de instalação do GitHub App para os repositórios
dos bundles. A chave privada fica no host controlador do Mjolnir, e o
controlador compartilha um token em cache entre o provisionamento, a retomada,
a sincronização de credenciais das sessões em execução e o comando
`mj github-token`.

## Criar e instalar o App

1. No GitHub, crie um GitHub App privado na sua conta ou organização.
   Consulte os guias do GitHub para [registrar um App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app)
   e [escolher as permissões](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/choosing-permissions-for-a-github-app).
2. Conceda as permissões de repositório **Contents: Read and write** e
   **Metadata: Read-only**. Adicione **Workflows: Read and write** somente se
   as sessões precisarem fazer push de alterações em arquivos de
   `.github/workflows`.
3. Instale o App em cada organização ou conta de usuário cujos repositórios o
   Mjolnir deve acessar. Limite a instalação aos repositórios necessários.
4. Crie uma chave privada para o App e copie o arquivo PEM dela para o host
   controlador. Restrinja o arquivo ao usuário do daemon, por exemplo com
   `chmod 600`.
5. Anote o ID do App e, opcionalmente, o ID de cada instalação, que aparece na
   página de configurações da instalação do App.

## Configurar o Mjolnir

Adicione isto ao `config.toml` do controlador:

```toml
[github.app]
app_id = 1234
private_key_path = "/home/mj/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

O mapa de instalações é opcional. Quando falta um proprietário, o Mjolnir
pergunta ao GitHub qual é a instalação do repositório ou da conta e guarda o
resultado em cache. O caminho da chave precisa ser legível no host controlador.
Reinicie o daemon depois de alterar a configuração do App.

Os subconjuntos de permissões são opcionais. Cada tabela é uma concessão
completa para o tipo de token dela: liste todas as permissões que o token deve
receber. Os nomes das permissões usam as chaves de permissão do GitHub, e os
valores são `"read"` ou `"write"`. Por exemplo, as sessões podem usar as
permissões listadas com acesso somente de leitura a statuses, enquanto os
tokens de `mj github-token` recebem acesso de escrita a statuses:

```toml
[github.app.session_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "read"
metadata = "read"

[github.app.token_permissions]
contents = "write"
pull_requests = "write"
issues = "write"
workflows = "write"
actions = "write"
checks = "write"
statuses = "write"
metadata = "read"
```

Adicione às duas tabelas quaisquer outras chaves de permissão exigidas pelo seu
GitHub App. Quando uma tabela é omitida, o Mjolnir não envia um campo
`permissions`, e o GitHub aplica a concessão completa da instalação. O Mjolnir
compara os níveis configurados com a instalação e se recusa a emitir um token
se a concessão for restrita demais. A limitação por repositório e os
subconjuntos de permissões se aplicam em conjunto.

Um `[github] session_token_path = "~/.secrets/gh_agents_pat"` opcional
substitui os tokens do App entregues às sessões por um PAT dedicado. Ele se
aplica a todos os destinos na inicialização, na reinicialização, na retomada e
na sincronização comum de credenciais. O arquivo é lido no host do daemon; um
arquivo ausente ou inválido informa um erro sem recorrer a outra fonte. Isso
não altera os tokens do App retornados por `mj github-token`.
Consulte [Configuração](/pt-br/configuration/#token-do-github-das-sessões-github).

Sem essa substituição nem `[github.app]`, o Mjolnir continua usando `GH_TOKEN`,
`GITHUB_TOKEN` ou `gh auth token`. A chave privada e os tokens de instalação não
são armazenados no banco de dados nem nos pontos de controle das sessões.

## Escopo dos tokens e limite por sessão

Cada sessão pode usar repositórios de uma única instalação do GitHub App. A
criação da sessão informa um erro quando o bundle dela precisa de mais de uma
instalação. Os tokens de sessão ficam limitados aos repositórios desse bundle;
o controlador mantém uma entrada de cache separada para cada instalação e cada
conjunto ordenado de repositórios. Os tokens são renovados quando restam menos
de 10 minutos de validade. As sessões locais, remotas e em contêiner em
execução recebem o token renovado por meio da sincronização de credenciais.

Use o cache compartilhado do daemon para obter um token para CI ou automação no
host:

```sh
export GH_TOKEN="$(mj github-token --owner acme)"
gh api /user
```

`--owner` retorna um token válido para a instalação inteira. Use `--repo` para
restringir um token ao repositório selecionado, ou repita-o para selecionar
vários repositórios da mesma instalação:

```sh
export GH_TOKEN="$(mj github-token --repo acme/project)"
export GH_TOKEN="$(mj github-token --repo acme/project --repo acme/tools)"
```

O comando rejeita conjuntos de repositórios que abrangem mais de uma
instalação.

O comando exige um daemon em execução e um App configurado. A saída dele é uma
credencial: mantenha-a fora dos logs e descarte-a quando o job terminar.
