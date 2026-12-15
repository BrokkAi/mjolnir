---
title: "Referência de configuração"
description: "Referência completa do config.toml do Mjolnir, incluindo perfis, segredos, bundles, máquinas, ambientes de execução, revisão, visualizador, caminhos e substituições por variáveis de ambiente."
sourceHash: "e2f81e496cfa"
---

O Mjolnir guarda a configuração por usuário em `config.toml`. Os espaços de
trabalho, as sessões, o histórico de prompts, as escolhas de recursos por
sessão, os rascunhos e os marcadores de leitura ficam no banco de dados de
estado do Mjolnir; eles não são campos deste arquivo.

Abra as **Configurações** com **prefix+s** para adicionar ou editar perfis de
agente, máquinas SSH, projetos, substituições de ambientes de execução e opções
da interface. A paleta de comandos (**prefix+:**) também oferece **Gerenciar
perfis de agente**, **Adicionar máquina**, **Gerenciar máquinas** e **Gerenciar
ambientes de execução**. **Adicionar máquina** pede o endereço SSH de outro
computador (`user@host` ou um `Host` da configuração SSH), dá à máquina o nome
do host, pergunta a ela o que consegue executar e adiciona os ambientes de
execução encontrados ali; a página dela mostra o motivo quando ela não responde,
e **Testar** pergunta novamente. Nenhum comando de configuração nem edição de
arquivo é necessário. **Detectar perfis**, na página **Perfis de agente**, pode
importar contas de agente existentes para revisão.

Os destinos locais padrão são fornecidos automaticamente: localhost, Podman,
Docker e Apple container no macOS. As entradas salvas substituem os padrões
deles. Os seletores de destino de nova sessão, de retomada e de movimentação
verificam todos os destinos em segundo plano, incluindo a conectividade SSH. As
verificações pendentes ou que falharam bloqueiam Avançar e mostram o motivo; pressione **prefix+shift+r** para
verificar novamente depois de corrigir o problema.
As verificações não iniciam serviços parados, e a inicialização faz uma
verificação prévia final.

As Configurações se recusam a remover ou reescrever uma configuração usada por
uma sessão ativa; adicione uma entrada alternativa ou pare a sessão primeiro.
Os padrões globais e a ativação de perfis continuam editáveis. **Detectar
perfis** e **Detectar ambientes de execução** nas Configurações executam a
descoberta novamente. Você também pode editar o `config.toml` diretamente.

Se uma sessão ativa fizer referência a um perfil, bundle ou destino ausente, o
Mjolnir ainda abre e marca essa sessão como precisando de reparo da
configuração. Selecione-a e pressione Enter para ver os detalhes do reparo, a
transcrição mantida dela ou as Configurações.
O menu de sessão da interface web também oferece orientações de reparo.
Restaure a entrada indicada nas Configurações e tente novamente. **Detectar
perfis** pode redescobrir instalações, mas não consegue reconstruir um bundle
arbitrário excluído nem um destino personalizado. As outras
sessões continuam acessíveis, e os diagnósticos de configuração não alteram o
estado de ciclo de vida armazenado da sessão afetada.

Consulte [Perfis e harness](/pt-br/profiles/),
[Espaços de trabalho e bundles](/pt-br/workspaces-bundles/)
e [Destinos](/pt-br/targets/) para os conceitos por trás desses campos.

## Localização e versão

Os caminhos padrão seguem os diretórios de configuração e de dados do sistema
operacional:

| Arquivo | Linux (diretórios XDG padrão) | macOS |
| --- | --- | --- |
| Configuração | `~/.config/mjolnir/config.toml` | `~/Library/Application Support/mjolnir/config.toml` |
| Banco de dados de estado | `~/.local/share/mjolnir/mj.sqlite3` | `~/Library/Application Support/mjolnir/mj.sqlite3` |

Defina `MJ_CONFIG_DIR` para substituir o diretório de configuração; o Mjolnir
acrescenta `config.toml` a ele. `MJ_DATA_DIR` substitui o diretório de dados.

Passe `--instance <name>` (forma curta `-i`, ou `MJ_INSTANCE=<name>`) para
executar uma cópia totalmente isolada: a configuração, o banco de dados, o
daemon e os logs passam para `instances/<name>` dentro dos diretórios padrão.
Para `--instance dev`:

| Arquivo | Linux | macOS |
| --- | --- | --- |
| Configuração | `~/.config/mjolnir/instances/dev/config.toml` | `~/Library/Application Support/mjolnir/instances/dev/config.toml` |
| Banco de dados de estado | `~/.local/share/mjolnir/instances/dev/mj.sqlite3` | `~/Library/Application Support/mjolnir/instances/dev/mj.sqlite3` |

No macOS, a configuração e os dados compartilham o mesmo diretório de instância
em `Application Support`. Coloque entre aspas os caminhos que contêm espaços ao
usá-los em um shell. Cada instância executa o próprio daemon, de modo que
instâncias paralelas nunca compartilham sessões.
O nome só pode usar letras ASCII, dígitos, `.`, `-` e `_`. `MJ_CONFIG_DIR`/`MJ_DATA_DIR`
explícitos continuam tendo precedência sobre os diretórios de instância.

Todo arquivo atual começa com a versão de esquema obrigatória:

```toml
version = 25
```

As chaves de nível superior estão listadas abaixo. A antiga opção
`[mailbox] enabled` também é aceita na leitura e é salva em
`[github.watch] enabled`.

| Chave | Tipo TOML | Obrigatória | Padrão | Finalidade |
| --- | --- | --- | --- | --- |
| `version` | inteiro | sim | nenhum | Versão do esquema de configuração; use `25`. |
| `sidebar_size` | enum de string | não | `"standard"` | Tamanho da barra lateral Sessões compartilhada: `minimized`, `standard` ou `maximized`. |
| `language` | enum de string | não | `"auto"` | Idioma da interface (terminal, visualizador web e aplicativo desktop): `auto`, `en`, `fr`, `es` ou `pt-BR`. `auto` segue a localidade do computador ou do navegador (`LC_ALL`, `LC_MESSAGES`, `LANG` ou `LANGUAGE`, ou a configuração de idioma do próprio sistema no Windows e no macOS) quando o Mjolnir está traduzido para ela, e mostra inglês caso contrário. |
| `sessions_side` | enum de string | não | `"left"` | Colocar a barra lateral Sessões à esquerda (`left`) ou à direita (`right`). |
| `show_stopped_sessions` | booleano | não | ignorado | Descontinuado. É aceito na leitura dos arquivos de configuração, mas não tem efeito e é omitido no próximo salvamento. As sessões suspensas são listadas na caixa de diálogo de retomada. Uma sessão parada cuja falha precisa de você também continua em Sessões até ser dispensada, retomada ou destruída. |
| `spinner` | enum de string | não | `"scan"` | Animação de atividade: `scan`, `pulse`, `wave`, `bars`, `shimmer` ou `globe`. |
| `theme` | enum de string | não | `"midnight"` | Paleta de cores do terminal: `auto`, `midnight`, `light`, `darcula`, `high-contrast`, `high-contrast-light`, `colorblind-dark`, `colorblind-light`, `catppuccin-mocha`, `catppuccin-latte`, `campbell`, `one-half-dark`, `one-half-light`, `solarized-dark`, `solarized-light`, `terminal-dark`, `terminal-light` ou `mono` (sem cores). `auto` pergunta ao terminal a cor de fundo dele na inicialização e usa `midnight` em um fundo escuro e `light` em um claro, ou `midnight` quando o terminal não responde. As paletas para daltonismo mantêm as falhas distinguíveis do sucesso e dos avisos com daltonismo vermelho-verde ou azul-amarelo. As paletas Campbell, One Half e Solarized correspondem aos esquemas de mesmo nome do Windows Terminal; `terminal-dark` e `terminal-light` usam o fundo e as 16 cores ANSI do próprio terminal, com um cinza neutro para o texto secundário. Uma variável de ambiente `NO_COLOR` não vazia seleciona `mono`, independentemente desta configuração. |
| `phone` | tabela | não | valores padrão de `[phone]` | Configurações do visualizador no navegador. |
| `advanced` | tabela | não | valores padrão de `[advanced]` | Configurações opcionais de exibição no terminal. |
| `notify` | tabela | não | valores padrão de `[notify]` | Como o dashboard do terminal informa as sessões que precisam de você. |
| `guardian` | tabela | não | valores padrão de `[guardian]` | Configurações do guardião de aprovação de ferramentas. |
| `images` | tabela | não | vazio | Repositório de imagens de projeto publicadas e atribuições aos bundles. |
| `mcp` | tabela | não | vazio | Servidores MCP stdio que todas as sessões recebem. |
| `review` | tabela | não | valores padrão de `[review]` | Configurações dos revisores para a revisão de push. |
| `jev` | tabela | não | ativado | Classificação de turnos hospedada e a recuperação de cota que depende dela. |
| `daemon` | tabela | não | executado no host | Onde o daemon é executado: neste computador, em um contêiner ou em um host SSH. |
| `sessionwiki` | tabela | não | valores padrão de `[sessionwiki]` | Índice do Histórico de sessões e arquivamento automático. |
| `keys` | tabela | não | valores padrão de `[keys]` | A tecla de prefixo e os atalhos de teclado de todos os comandos. |
| `profiles` | tabela de tabelas nomeadas | não | vazio | Contas e diretórios home de harness nomeados. |
| `bundles` | tabela de tabelas nomeadas | não | vazio | Conjuntos nomeados de repositórios para destinos gerenciados. |
| `github` | tabela | não | App ausente; observador ativado | Credenciais do GitHub App e configurações do observador de eventos. |
| `machines` | tabela de tabelas nomeadas | não | vazio | Hosts nomeados em que as sessões são executadas. `local` está implícita mesmo quando ausente. |
| `targets` | tabela de tabelas nomeadas | não | vazio | Ambientes de execução nomeados, cada um indicando a máquina em que é executado. |
| `subagents` | tabela | não | valores padrão de `[subagents]` | Escolhas de tarefa globais e limites para os agentes filhos do Mjolnir. |
| `build_cache` | tabela | não | nenhum | Entrada legada de compatibilidade. Uma desativação global é migrada para as máquinas existentes e omitida ao salvar. |

A tela Configurações do terminal agrupa a tecla de prefixo, `language`,
`sessions_side`, `spinner` e `theme` em **Interface**. Esse é um agrupamento de
apresentação: o prefixo continua em `keys.prefix`, enquanto os outros quatro
campos continuam no nível superior do `config.toml`.

Um arquivo ausente ou vazio é tratado como a configuração padrão na versão 25.
As versões mais antigas recebem os padrões na memória e são atualizadas no
próximo salvamento comum. Campos desconhecidos nos esquemas atuais de nível
superior, do visualizador, de revisão, de perfil, de bundle e de repositório são
erros. Se um arquivo declarar uma versão mais nova do que este build entende, o
Mjolnir aproveita as seções que consegue ler, mas trata o arquivo como somente
leitura. O `mj doctor` informa esse estado; atualize o Mjolnir antes de
alterá-lo.

Os IDs de perfil, bundle, repositório, máquina e ambiente de execução seguem
todos a mesma regra: de 1 a 64 letras ASCII, dígitos, `.`, `-` ou `_`. Os IDs
`.` e `..` não são permitidos. Os IDs são os nomes das tabelas TOML, por exemplo
`work` em `[profiles.work]`.

As sessões são criadas explicitamente pelo assistente Nova sessão ou pela
CLI/API. Abrir um espaço de trabalho vazio não cria uma sessão. As configurações
antigas de `[startup]` são ignoradas e removidas na próxima vez que a
configuração for salva.

## Opções avançadas de exibição `[advanced]`

A tabela opcional `[advanced]` controla detalhes úteis ao diagnosticar a
atividade, sem alterar como as sessões são executadas:

```toml
[advanced]
detailed_activity_clocks = false
session_order = "project"
# symbols = "ascii"
```

| Campo | Tipo TOML | Padrão | Comportamento |
| --- | --- | --- | --- |
| `detailed_activity_clocks` | booleano | `false` | Quando ativado, as linhas normais de sessão e o cabeçalho da conversa mostram relógios separados de turno, de etapa e de trabalho em segundo plano. |
| `session_order` | `"project"` ou `"priority"` | `"project"` | `project` agrupa as sessões sob um título por projeto, na ordem de criação. `priority` lista primeiro as sessões que precisam de você (aguardando, com falha, não lidas, trabalhando, ociosas), sem títulos de projeto. |
| `tool_output` | `"grouped"` ou `"inline"` | `"grouped"` | Recolher as chamadas concluídas em conjunto ou mostrar as chamadas em linha. |
| `tool_output_lines` | inteiro | `5` | Linhas de saída em linha, incluindo o marcador de omissão; zero oculta a saída. |
| `auto_afk_minutes` | inteiro | `0` | Minutos sem entrada do operador antes do modo ausente; zero o desativa. |
| `symbols` | `"unicode"` ou `"ascii"` | não definido | Com quais glifos o dashboard desenha as marcas de status, as bordas, as barras dos gráficos e os separadores. Quando não definido, segue o terminal: ASCII quando `TERM` é `linux` ou quando a localidade (`LC_ALL`, `LC_CTYPE`, `LANG`) não indica nenhuma codificação UTF-8, e Unicode nos outros casos. |
| `implementation` | `"rust"` ou `"go"` | não definido | Resquício da v3.1.0, que oferecia o build Go ao lado do Rust; deixe-o sem definir. O Mjolnir é publicado apenas como o build Go, e a migração de uma instalação Rust não tem volta: o build Go faz upgrade do armazenamento, e o build Rust não consegue mais abri-lo depois. `"go"` não muda nada, e `"rust"` é ignorado com um aviso que diz isso. As Configurações mostram o campo somente quando o arquivo já o define, para que ele possa ser removido. |

A tela Configurações do terminal edita essas configurações em **Avançado**. Os
relógios detalhados não alteram como as sessões são executadas: o status
`Running` normal continua durante o turno de origem e o trabalho em segundo
plano dele.

## Teclas `[keys]`

A tabela opcional `[keys]` redefine a tecla de prefixo e todos os comandos que
ela aciona. O Mjolnir segue o modelo do tmux, descrito em [Interface do
terminal](/pt-br/terminal-surface/#tecla-de-prefixo): pressione o prefixo, solte-o e
depois pressione uma segunda tecla. Uma edição aqui entra em vigor na próxima
vez que o daemon recarregar o arquivo, em cerca de um segundo. A tela
Configurações do terminal expõe o prefixo em **Interface**; edite os atalhos dos
comandos manualmente.

```toml
[keys]
prefix = "ctrl+b"
new_session = "prefix+c"
refresh = ["prefix+shift+r", "f5"]
switch_workspace = "prefix+1..9"
pane_preset = ""
```

Cada campo recebe uma string de tecla ou uma lista delas; uma lista associa
todas as strings dela ao mesmo comando. Uma string vazia (`""`) remove um atalho
padrão. A forma de intervalo `1..9`, opcionalmente com um modificador à frente,
como `ctrl+1..9`, só é aceita em `switch_workspace`; ela se expande em nove
atalhos, um por dígito.

Uma string de tecla é formada por tokens de modificadores unidos por `+`,
seguidos do nome de uma tecla. Os modificadores são `ctrl`/`control`,
`alt`/`option`/`meta`, `shift` e `cmd`/`command`/`super`.
Os nomes de teclas incluem `space`, `enter`/`return`, `esc`/`escape`, `tab`,
`backspace`/`bs`, `delete`, `insert`, `home`, `end`, `pageup`, `pagedown`, as
teclas de seta, `f1`–`f12`, nomes de pontuação como `slash`, `semicolon` e
`backtick`, e qualquer caractere individual. Uma letra maiúscula é lida como a
letra minúscula mais `shift`. Um atalho que só deve ser acionado depois da tecla
de prefixo leva o marcador `prefix+`, por exemplo `prefix+shift+n`; um
atalho escrito sem esse marcador é acionado diretamente, sem prefixo.

Os atalhos padrão:

| Campo | Padrão | Ação |
| --- | --- | --- |
| `prefix` | `ctrl+b` | A própria tecla de prefixo |
| `help` | `prefix+?` | Abrir a paleta de comandos (alias legado) |
| `settings` | `prefix+s` | Abrir as Configurações |
| `detach` | `prefix+q` | Desconectar este terminal |
| `new_session` | `prefix+c` | Abrir o assistente de criação de sessão |
| `resume` | `prefix+g` | Abrir a caixa de diálogo de sessões em todas as sessões em execução, com as listas de retomada, importação e arquivo nas outras abas |
| `workspace_manager` | `prefix+shift+n` | Abrir o gerenciamento de espaços de trabalho |
| `focus_workspaces` | `prefix+w` | Colocar o foco na linha de abas dos espaços de trabalho |
| `next_workspace` | `prefix+n` | Selecionar o próximo espaço de trabalho |
| `previous_workspace` | `prefix+p` | Selecionar o espaço de trabalho anterior |
| `switch_workspace` | `prefix+1..9` | Selecionar um espaço de trabalho pelo número |
| `next_pane` | `prefix+tab` | Colocar o foco no próximo painel de apoio |
| `previous_pane` | `prefix+shift+tab` | Colocar o foco no painel de apoio anterior |
| `pane_size` | `prefix+shift+z` | Alternar o tamanho do painel de apoio em foco |
| `pane_preset` | `prefix+b` | Alternar a predefinição de painéis do dashboard |
| `refresh` | `prefix+shift+r` | Atualizar a capacidade dos destinos e a cota dos perfis |
| `palette` | `prefix+:` | Abrir a paleta de comandos |
| `cancel_operation` | `prefix+shift+c` | Cancelar uma inicialização, retomada ou parada em andamento |
| `mark_all_read` | `prefix+a` | Marcar como lida a atividade não lida das sessões |
| `next_attention` | `prefix+o` | Ir para a próxima sessão que precisa de você |
| `previous_attention` | `prefix+shift+o` | Ir para a sessão anterior que precisa de você |
| `web_viewer` | `prefix+u` | Mostrar o endereço e o código de acesso do visualizador web |
| `rename_session` | `prefix+shift+t` | Renomear a sessão selecionada |
| `toggle_transcript_rendering` | `prefix+t` | Alternar entre a transcrição renderizada e a bruta |
| `toggle_dictation` | `prefix+m` | Iniciar ou parar o ditado |
| `changed_files` | `prefix+d` | Listar os arquivos alterados da sessão selecionada |
| `open_subagents` | `prefix+shift+a` | Mostrar os subagentes da sessão selecionada |
| `session_actions` | `prefix+.` | Abrir o menu de ações da sessão selecionada (também `.` no painel Sessões) |
| `interrupt_turn` | `prefix+i` | Interromper o turno em execução da sessão selecionada (Esc na caixa de mensagem faz o mesmo) |
| `rename_workspace` | `prefix+shift+w` | Renomear o espaço de trabalho atual na caixa de diálogo de espaços de trabalho |
| `close_workspace` | `prefix+shift+d` | Fechar o espaço de trabalho atual pela caixa de diálogo de espaços de trabalho |
| `suspend_session` | `prefix+shift+x` | Suspender a sessão selecionada (pergunta antes) |
| `restart_session` | sem atalho | Reiniciar a sessão selecionada |
| `move_session` | sem atalho | Mover a sessão selecionada para outro destino |
| `destroy_session` | sem atalho | Excluir a sessão selecionada |
| `container_settings` | sem atalho | Editar as configurações do contêiner da sessão selecionada |
| `manage_profiles` | sem atalho | Abrir o gerenciamento de perfis |
| `manage_targets` | sem atalho | Abrir o gerenciamento de destinos |
| `manage_machines` | sem atalho | Abrir o gerenciamento de máquinas |
| `restart_daemon` | sem atalho | Reiniciar o daemon do Mjolnir |
| `notice_log` | sem atalho | Mostrar os últimos avisos que o rodapé informou |
| `change_go_setup` | sem atalho | Alterar a configuração de início rápido do `mj go` |
| `cycle_spinner` | sem atalho | Alternar o estilo do indicador de atividade |

As ações listadas como sem atalho não têm tecla padrão porque são destrutivas
ou pouco frequentes, de modo que uma tecla pressionada por engano não deve
executá-las; use a paleta de comandos (`prefix+:`) ou associe-as aqui.

A área principal mostra uma visualização por vez (consulte [Prioridade e a área
de visualização da sessão](/pt-br/terminal-surface/#prioridade-e-a-área-de-visualização-da-sessão)),
por isso os comandos de painel de conversa da antiga grade dividida foram
descontinuados. Os campos deles (`split_vertical`, `split_horizontal`,
`close_pane`, `focus_pane_left`, `focus_pane_down`, `focus_pane_up`,
`focus_pane_right`, `zoom`, `last_pane`, `resize_mode`, os quatro campos
`swap_pane_*` e os quatro campos `resize_pane_*`) continuam aceitos para que os
arquivos existentes sejam carregados; as teclas deles apenas mostram um aviso de
que o comando foi descontinuado.

O carregamento da configuração rejeita uma tabela `[keys]` inválida, como
qualquer outro erro de configuração, com uma exceção: um atalho que você escreve
desloca silenciosamente um atalho padrão na mesma tecla, porque associar um
comando a uma tecla que é o padrão de outro comando é a forma normal de mover
uma tecla.

- O prefixo precisa ser uma combinação com modificador (com `ctrl`, `alt` ou
  `super`) ou uma tecla de função; uma letra sozinha ou uma combinação apenas
  com `shift` é rejeitada.
- Um atalho direto (sem o marcador `prefix+`) em um caractere imprimível sem
  modificador é rejeitado, porque a caixa de mensagem lê essa tecla como texto;
  escreva `"prefix+<key>"` em vez disso.
- Um atalho direto em `ctrl+c` ou `ctrl+v` é rejeitado: o dashboard e a caixa
  de mensagem já os tratam como cancelar e colar.
- Um atalho direto cuja tecla é igual ao prefixo é rejeitado com `the prefix
  key cannot also be a direct binding`, porque essa tecla já ativa o prefixo e
  nunca chegaria ao comando.
- Um atalho com prefixo cuja tecla é igual ao próprio prefixo é rejeitado,
  porque essa combinação é reservada para enviar a tecla de prefixo literal
  (consulte [Interface do terminal](/pt-br/terminal-surface/#tecla-de-prefixo)).
- Dois atalhos escritos pelo usuário na mesma tecla são rejeitados com um erro
  que nomeia os dois campos, por exemplo `keys.pane_preset = "prefix+space": already bound
  by keys.help`.

Essa sintaxe de strings de tecla corresponde à da própria tabela `[keys]` do
[herdr](https://github.com/herdrdev/herdr), de modo que uma linha pode ser
copiada entre os dois arquivos de configuração sem alterações.

## Notificações `[notify]`

A tabela opcional `[notify]` controla como o dashboard do terminal informa uma
sessão que você não está olhando quando ela faz uma pergunta, falha ou termina
com uma resposta que você não leu. A sessão cuja conversa está na tela nunca
notifica.

```toml
[notify]
mode = "terminal"
bell = true
delay_seconds = 2
title = true
```

| Campo | Tipo TOML | Padrão | Comportamento |
| --- | --- | --- | --- |
| `mode` | `"off"`, `"terminal"` ou `"system"` | `"terminal"` | `terminal` emite o sinal sonoro do terminal, que chega até você por SSH e por multiplexadores. `system` também publica uma notificação da área de trabalho por meio do `osascript` no macOS, do `notify-send` no Linux ou de uma notificação do PowerShell no Windows. `off` não informa nada. |
| `bell` | booleano | `true` | Se cada notificação emite o sinal sonoro do terminal. Desative-o com `mode = "system"` para ter notificações da área de trabalho silenciosas. |
| `delay_seconds` | inteiro | `2` | Por quanto tempo uma sessão precisa continuar precisando de você antes de ser informada, para que uma pergunta que o próprio agente responde fique em silêncio. |
| `title` | booleano | `true` | Manter o título da janela do terminal mostrando as contagens, por exemplo `mj · 2 waiting · 1 unread`, independentemente de `mode`. |

A tela Configurações do terminal edita essas configurações em
**Notificações**.

Consulte [notificações](/pt-br/notifications/) para a caixa de entrada e as
interfaces de entrega.

## Visualizador web `[phone]`

O nome histórico da seção continua sendo `phone`, embora ela controle o
visualizador web.

```toml
[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true
# tls_cert = "/absolute/path/fullchain.pem"
# tls_key = "/absolute/path/private-key.pem"
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | não | `true` | Inicia o visualizador com o daemon. |
| `bind` | string | não | `"127.0.0.1:3765"`; uma instância nomeada usa uma porta entre 38000 e 38999 | Precisa ser interpretável como um endereço de socket numérico, incluindo uma porta. |
| `tailscale_detect` | booleano | não | `true` | Permite a descoberta e a renovação automáticas de um certificado `ts.net` confiável. |
| `tls_cert` | string de caminho | não | não definido | Caminho da cadeia de certificados. Precisa estar acompanhado de `tls_key`. |
| `tls_key` | string de caminho | não | não definido | Caminho da chave privada. Precisa estar acompanhado de `tls_cert`. |

Uma instância nomeada (`MJ_INSTANCE=<name>` ou `mj --instance <name>`) que não
define `bind` escuta em `127.0.0.1` em uma porta entre 38000 e 38999 calculada a
partir do nome dela. A porta continua a mesma entre reinicializações do daemon,
de modo que um link de login salvo nos favoritos continua funcionando, e ela não
colide com a porta 3765 da instância padrão. Se a porta estiver ocupada mesmo
assim, por exemplo por outra instância nomeada cujo nome corresponde à mesma
porta, o visualizador informa o conflito e fornece a linha `bind` exata a ser
adicionada em `[phone]`. Os comandos `mj` que usam a API HTTP,
como `mj sessions`, `mj prompt` e `mj message`, precisam do listener do
visualizador e falham até que o conflito seja resolvido.

Um `bind` fora do loopback é rejeitado, a menos que os dois caminhos TLS
explícitos estejam presentes. Quando a detecção do Tailscale é bem-sucedida, o
Mjolnir pode anunciar um listener seguro fora do loopback sem alterar o
loopback configurado como alternativa. O TLS explícito tem precedência. Consulte
[Visualizador web](/pt-br/web-viewer/) para o acesso e o login.

## Guardião `[guardian]`

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | não | `true` | Ativa ou desativa globalmente o guardião de permissões do Mjolnir em todos os perfis. `false` envia as solicitações pendentes diretamente para você nas revisões do daemon e nas novas sessões, substituindo `mjolnir_guardian = true` definido por perfil. |
| `local_classifier` | booleano | não | `true` | Executa a primeira etapa local, que só aprova, com o Wolf Defender Jev ONNX zero-shot, antes de escalar para a revisão utilitária ou pelo ACP. `false` pula a Etapa 1 imediatamente, sem carregar o modelo local. |
| `use_gpu` | booleano | não | `true` | Permite que o classificador Wolf local use um provedor de execução em GPU quando disponível (`false` mantém a inferência da Etapa 1 na CPU). Entra em vigor na próxima vez que o servidor em segundo plano iniciar. |
| `gpu_device` | inteiro | não | dispositivo padrão | Índice legado do dispositivo GPU para o classificador local. Limpe-o para permitir a seleção automática do WebGPU; o DirectML usa o adaptador padrão. Entra em vigor na reinicialização do daemon. |
| `container_permissions` | string | não | `yolo` | Política de aprovação para os contêineres recém-criados: `yolo` ou `guardian`. |

No Linux, `use_gpu` usa WebGPU sem instalar CUDA. Se o driver gráfico rejeitar todos os adaptadores de hardware mas oferecer Vulkan por software, o WebGPU pode usar emulação por software, correta mas possivelmente mais lenta que a inferência na CPU.

## Revisão automática `[review]`

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "high"

[[review.reviewers]]
model = "gpt-6.1-sol"
effort = "medium"
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `brief_writer` | tabela | não | não definido | Redator opcional do resumo de relação: `enabled` (booleano, padrão `false`), `model` (string, obrigatório quando ativado) e `effort` (string opcional). |
| `reviewers` | array de tabelas | não | vazio | Até três escolhas, cada uma com um `model` não vazio e um `effort` opcional. Cada escolha é atendida por um perfil ativado que oferece esse modelo e esse esforço. |

Uma lista de revisores vazia significa que nenhum revisor está configurado. Pressione **Configurar automaticamente** em Configurações → Revisão de código para escolher os revisores a partir dos modelos anunciados pelos perfis ativados. A primeira combinação disponível vence: Terra com esforço alto mais Sol com esforço médio; dois revisores Sonnet com esforço alto; dois revisores DeepSeek Pro com esforço alto; dois revisores Grok com esforço alto; ou dois revisores Kimi com esforço alto. Os outros provedores, incluindo Gemini, GLM e Muse, usam duas cópias do melhor modelo completo anunciado com esforço alto. Quando Terra e Sol estão disponíveis, os modelos da Anthropic não são adicionados. Dentro de uma família, os modelos completos têm preferência sobre as variantes reduzidas, como Flash ou Mini; depois, as ofertas por assinatura vencem as ofertas cobradas por uso; depois, os modelos oferecidos por mais perfis ativados; e, por fim, a versão anunciada mais nova. Se não houver correspondência, escolha os revisores em **Configurações → Revisão de código**. Os revisores são executados como sessões filhas ocultas, com conversas independentes. Consulte [Revisão de código](/pt-br/turn-review/).

A revisão de push está disponível para sessões principais do Claude Code, Codex, DSH, Antigravity e Kimi. Elas recebem `request_review` e uma barreira antes do push; os outros harness são executados sem revisão e recebem um aviso na transcrição.

As configurações antigas `enabled`, `count`, `profile`, `model`, `effort` e `tier` continuam legíveis. Salvar grava a nova lista de revisores. Um modelo explícito antigo se torna até três escolhas de revisor. Na inicialização do daemon, uma seleção Auto antiga é atualizada uma vez, depois da descoberta de recursos, e salva como linhas de revisores escolhidos, ou como uma lista vazia quando nenhum modelo se qualifica.

`mj new` e `mj import <harness>` aceitam `--review off|push` e o repetível `--reviewer MODEL[:EFFORT]` (até três). Uma escolha de revisor no nível da sessão substitui `[review]` para essa sessão e ativa a revisão, a menos que a sessão use `--review off`. `/review` inicia uma revisão de push do trabalho com commit.

No terminal, esses campos de revisão são editados dentro das **Configurações**,
para que um único Salvar ou Cancelar se aplique ao rascunho inteiro da
configuração. As Configurações conseguem descobrir as opções de modelo e de
esforço compatíveis do perfil de revisão selecionado e filtram a lista de
perfis para os perfis de revisor compatíveis.

## Onde o daemon é executado `[daemon]`

No terminal ou na interface web, isso fica em **Configurações → Configuração →
Daemon**. Salvar uma alteração move o daemon imediatamente; as sessões em
execução continuam.

```toml
[daemon]
runtime = "podman"
image = "ghcr.io/brokkai/mjolnir/daemon:latest"
mounts = ["/srv/projects"]
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `runtime` | string | não | `"host"` | `"host"` executa `mj daemon-run` como um processo neste computador. `"podman"` ou `"docker"` o executa em um contêiner desse mecanismo; `"ssh"` se conecta a um daemon remoto. Os ambientes de execução de contêiner precisam do Linux; nos outros sistemas, o daemon é executado no host e informa isso. |
| `host` | string | não | não definido | Endereço OpenSSH para o ambiente de execução `ssh`. |
| `instance` | string | não | instância do cliente selecionada | Instância remota para SSH. |
| `ssh_args` | array de strings | não | `[]` | Argumentos OpenSSH adicionais. |
| `remote_command` | string | não | `"mj"` | Executável no PATH do shell de login remoto. |
| `image` | string | não | a imagem de daemon deste build | A imagem do contêiner do daemon. |
| `mounts` | array de caminhos absolutos | não | `[]` | Outros diretórios do host que o contêiner do daemon vê no mesmo caminho. |

O daemon no contêiner é o próprio `mj` da imagem, compilado na imagem a partir
do mesmo commit que o seu `mj`. O Mjolnir só usa uma imagem quando o rótulo
`org.brokk.mjolnir.revision` dela corresponde à revisão do seu build: a `image`
configurada ou, quando nenhuma está configurada, a imagem de daemon deste build
ou qualquer imagem local que tenha esse rótulo. As imagens de versão publicada
sempre correspondem à versão delas. Para um build de desenvolvimento,
`scripts/build-daemon-image.sh docker` (ou `podman`) cria uma imagem
correspondente a partir da cópia de trabalho. Sem uma, o daemon é executado
neste computador e informa o motivo.

O contêiner do daemon é um único contêiner de longa duração por instância. Ele
usa os namespaces de rede e de processos deste computador e é executado com o
seu próprio usuário, de modo que os clientes alcançam o daemon no mesmo
endereço de loopback e com o mesmo ID de processo que um daemon no host. Ele
monta o seu diretório home, os diretórios de dados e de configurações do
Mjolnir, `/tmp` e o seu diretório de execução nos caminhos do host, além de
`mounts`. As sessões locais também são executadas no contêiner, com as
ferramentas e o worker da imagem, e continuam em execução quando o daemon é
substituído. As sessões em contêiner alcançam o mecanismo do host pelo socket
dele: o `/var/run/docker.sock` do Docker ou o seu socket do Podman, que o
Mjolnir inicia com `systemctl --user start podman.socket` quando ele não está em
execução. Uma mudança de imagem ou de montagens gera um novo contêiner. O
contêiner anterior é removido quando nenhuma sessão é executada nele.

## Serviço Jev hospedado `[jev]`

```toml
[jev]
enabled = false
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | não | `true` | `false` interrompe todas as solicitações ao serviço Jev hospedado: a classificação de turnos e a recuperação de cota. |
| `fastino_key` | string ou referência de ambiente/segredo | não | não definido | Chave da Fastino; aceita as mesmas formas de valor que as entradas de ambiente dos perfis. |

O GLiDE (Fastino), por meio do proxy hospedado, classifica as solicitações
atuais. O veredito de turno concluído usa evidências recentes da conversa e da
atividade; os outros classificadores recebem as evidências específicas da
tarefa deles. [Limites de
segurança](/pt-br/security/#o-que-sai-desta-máquina-por-padrão) lista
exatamente o que cada solicitação envia e para onde.

Com `enabled = false`:

- Os workers não classificam os turnos. Um turno termina quando o harness o
  encerra. Um turno que fica inativo enquanto o agente espera por uma
  resposta continua **Trabalhando** até que o harness informe o fim do turno, e,
  depois de uma resposta, o estado da sessão segue os relatórios de tarefas em
  segundo plano do próprio harness.
- A recuperação de cota não é executada: uma sessão parada por um limite de
  cota não é retomada depois da renovação.

Os workers leem a opção quando iniciam, de modo que uma sessão em execução
segue o novo valor depois da próxima vez que for retomada ou reiniciada. No
terminal, a opção fica em **Configurações → Privacidade → Jev (serviço
hospedado)**.

## Eventos do GitHub `[github.watch]`

`enabled` é um booleano que tem `true` como padrão e controla o observador do
GitHub independentemente de `[jev]`. O observador inscreve automaticamente as
sessões nos pull requests e nas issues que elas criam ou comentam e consulta
periodicamente a atividade posterior.
Os subagentes workers atribuem a atividade deles à sessão dona. A antiga chave
`[mailbox] enabled` ainda é carregada silenciosamente; salvar grava
`[github.watch] enabled`.

`interval_seconds` controla o intervalo de consulta, e `api_base` seleciona o
endpoint da API do GitHub.

`mj new --no-github-events` impede que o observador do GitHub registre a sessão
como destino de entrega. Os subagentes herdam a flag. Esse é o único efeito da
flag.

O observador detecta issues e pull requests criados, comentados ou revisados
por sessões de nível superior e orquestradoras (e por subagentes workers em nome
da sessão dona), inclusive em repositórios fora da cópia de trabalho da sessão.
Os itens observados acompanham cursores independentes da linha do tempo e dos
comentários de revisão de pull request, salvos por item no SQLite, eliminando
IDs de eventos repetidos e suprimindo as próprias ações de uma sessão. Os
avisos sempre incluem o nome do repositório.

Consulte [GitHub Watch](/pt-br/github-watch/) para a entrega de eventos.

## Histórico de sessões `[sessionwiki]`

O [SessionWiki](https://github.com/jbellis/sessionwiki) é uma ferramenta
separada que indexa sessões de programação com IA de muitas ferramentas em um
único índice de texto completo em SQLite. O daemon sempre grava as sessões do
Mjolnir nesse índice com o nome de ferramenta `mjolnir`, e o Histórico de
sessões pesquisa nele. Esta seção só escolhe se as sessões antigas são
arquivadas, porque o arquivamento é a única parte que exclui alguma coisa.

```toml
[sessionwiki]
archive_after_days = 30
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `archive_after_days` | inteiro | não | não definido (manter todas as sessões) | As sessões suspensas mais antigas do que esse número de dias são removidas do Mjolnir depois que o índice de histórico as indexa. `0` é rejeitado. |

Uma chave `enabled` gravada por um build anterior ainda é lida e depois
ignorada; a indexação não é mais opcional.

Como a indexação está sempre ativada e o Histórico de sessões pesquisa no índice
e em nada mais, o primeiro upgrade para este build cria o índice antes que
Retomar possa ser pesquisado.
A caixa de pesquisa mostra **Indexando…** até que essa primeira criação termine,
o que, em um grande corpus de sessões de outras ferramentas, pode levar vários
minutos. A lista e as abas funcionam durante todo o processo, e a caixa se abre
sozinha quando a criação termina.

O índice de histórico usa o local e o formato padrão do SessionWiki. Não há uma
configuração para o caminho do índice; defina `SESSIONWIKI_DATA` se você movê-lo.
Um daemon executado com um `MJ_DATA_DIR` substituído indexa em
`$MJ_DATA_DIR/sessionwiki`, de modo que um daemon de teste ou de laboratório
nunca grava no seu próprio índice. Cada instância do Mjolnir indexa apenas as
próprias sessões, e todas as instâncias compartilham o mesmo nome de
ferramenta, de modo que uma única pesquisa cobre todas elas.

Consulte [Histórico de sessões](/pt-br/sessions/#histórico-de-sessões)
para o que o arquivamento exclui e mantém e para a regra de que a ferramenta de
linha de comando `sessionwiki` precisa corresponder à versão que o Mjolnir
vincula.

## Subagentes `[subagents]`

Uma sessão do Claude, Codex, DSH ou OpenCode pode usar a ferramenta
`spawn_worker` do Mjolnir. Criar e Mover oferecem
Nativos ou Mjolnir. Nativos usa a delegação do próprio harness. O OpenCode
recebe as ferramentas como `mj-agents_spawn` e assim por diante, fica sabendo
dos filhos concluídos no fim do turno dele (ele não tem
redirecionamento) e perde a própria ferramenta `subagent`, a menos que a escolha
seja Nativos. O ambiente de execução do DSH tem subagentes próprios: o Mjolnir
remove os plugins deles, a menos que a escolha seja Nativos, de modo que uma
sessão Mjolnir ou Nenhum não tem uma segunda árvore de delegação. O Mjolnir
precisa de uma escolha simples, configurada em Configurações → Subagentes ou no
config.toml, ou de uma substituição na sessão. A escolha sutil é opcional, mas
não pode ser configurada sem a simples. Cada categoria contém um ou mais pares
`(model, effort)` equivalentes entre si (no máximo um modelo por provedor, exceto para o oráculo):

```toml
[subagents]
max_concurrent = 8

[[subagents.primary]]
model = "your-claude-model"
effort = "high"

[[subagents.straightforward]]
model = "your-codex-model"
effort = "high"

[[subagents.subtle]]
model = "your-claude-model"
effort = "high"

[[subagents.oracle]]
model = "your-strongest-model"
effort = "high"
```

Quando `[[subagents.primary]]` está configurado, o `mj new` sem opções (sem
`--profile` nem `--model`) distribui a carga automaticamente entre as escolhas
principais configuradas.
`[[subagents.oracle]]` é opcional e independente das outras categorias: ele
pode ser definido sem a escolha simples. Ele indica o consultor somente leitura
por trás da ferramenta `ask_oracle`, oferecida automaticamente a todas as sessões proprietárias de um espaço de
trabalho, qualquer que seja a escolha de delegação delas. Ele também é consultado para uma segunda opinião
quando a revisão antes do push pausa em uma consulta. As antigas tabelas singulares `[subagents.<category>]` ainda são carregadas como listas de 1
elemento, e as chaves removidas `[subagents.yolo.*]` / `use_same_on_all_targets`
são ignoradas no carregamento e omitidas ao salvar.

Cada escolha exige um modelo não vazio. O esforço é opcional e, quando
especificado, precisa ser oferecido por esse modelo; o esforço omitido usa o
padrão do harness. O esforço adaptativo não é mais aceito. Cada escolha
configurada precisa ser oferecida por um perfil ativado antes que o Mjolnir
possa ser selecionado. As configurações antigas de subagentes por perfil são
ignoradas e descartadas ao salvar, sem migração para as escolhas globais.

Com os dois tipos configurados, defina o `task_type` da ferramenta
`spawn_worker` como `straightforward` para trabalho delimitado com um único
caminho claro, como localizar e mapear código, executar comandos exatos de
build, teste ou barreira e fazer pequenas edições mecânicas. Escolha `subtle`
para implementação em vários arquivos, incluindo designs já definidos,
execuções operacionais em várias etapas ou solução de problemas, diagnósticos
ambíguos, escolhas de design e trabalho com alto risco de bugs sutis. Escolha
pelo escopo e pelas ramificações. Com apenas a escolha simples configurada, o
`spawn_worker` omite `task_type`, e todos os filhos usam essa
escolha. A sessão principal delega o trabalho delimitado e cuida ela mesma do trabalho mais
complexo. O Mjolnir escolhe o perfil ativado que oferece o modelo e o esforço
desse tipo de tarefa com a maior folga de cota, ponderada pelos horários de
renovação.
O agente não pode substituir a seleção.
Os filhos não podem delegar. `mj new --subagents native|mjolnir|none` tem
Mjolnir como padrão. Se a delegação do Mjolnir não estiver configurada ou
estiver indisponível, Criar mostra um aviso e usa `native` onde houver suporte
ou `none` no Antigravity.
Um `--subagents mjolnir` ou `--orchestrators` explícito exige que a delegação do
Mjolnir esteja disponível. `mj move --subagents native|mjolnir|none` mantém a
política registrada quando omitido, incluindo qualquer substituição da sessão.
`--subagent-straightforward M` e `--subagent-subtle M` substituem de forma
independente o tipo de tarefa correspondente e implicam Mjolnir. Um tipo não
especificado usa a escolha global dele, de modo que uma substituição pode ser
combinada com uma escolha global. Cada modelo e cada esforço opcional precisam
ser oferecidos por um perfil ativado. Cada flag de esforço exige a flag de
modelo correspondente; `adaptive` e a combinação de uma substituição com
`native` ou `none` são rejeitados. O esforço omitido usa o padrão do harness. As
flags descontinuadas `--subagent-model` e `--subagent-effort` falham com uma
orientação para usar as quatro flags por tipo. `none` (somente na CLI) não dá a
uma sessão nenhuma ferramenta de delegação, qualquer que seja o harness dela.

Quando `[subagents].oracle` está configurado, todas as sessões que possuem um espaço de trabalho recebem automaticamente o oráculo somente leitura, independentemente da política de delegação. `--subagent-oracle M` substitui o modelo do oráculo nesta sessão; `--subagent-oracle-effort E` é opcional, exige o modelo e rejeita `adaptive`.

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `primary` | tabela ou array de tabelas | não | vazio | Escolhas de modelo e de esforço opcional para a inicialização automática principal e para os orquestradores. |
| `straightforward` | tabela ou array de tabelas | não | vazio | Escolhas de modelo e de esforço opcional para o trabalho simples. |
| `subtle` | tabela ou array de tabelas | não | vazio | Escolhas de modelo e de esforço opcional para o trabalho sutil. |
| `oracle` | tabela ou array de tabelas | não | vazio | Escolhas de modelo e de esforço opcional para o oráculo somente leitura. |
| `oracle_mode` | string | não | `"balance"` | `"balance"` escolhe um oráculo por sessão pela cota restante; `"pool"` envia cada pergunta a todos os oráculos configurados e retorna juntas as respostas identificadas. |
| `max_concurrent` | inteiro | não | `8` | Entre `1` e `64` vagas. Os workers ativos que compartilham um ambiente contam para o dono dele. Cada orquestrador ativo com ambiente próprio usa uma vaga sob a sessão principal dele, e os workers dele contam para o limite do próprio orquestrador. Os workers ativos ociosos ocupam uma vaga. [Subagentes em repouso](/pt-br/sessions/#subagentes-em-repouso), revisores e oráculos não contam. |

Um arquivo de configuração gravado antes de existir a escolha por sessão ainda
pode ter uma chave `enabled` aqui. Ela é lida e ignorada, e um salvamento a
descarta.

O Mjolnir executa cada filho com o modelo e o esforço configurados em um perfil
ativado compatível com essa seleção. Os perfis com cota sobrando têm mais
chances de ser escolhidos. Cada janela de cota (por exemplo, a de 5 horas e a
semanal) é comparada com um gasto uniforme ao longo da janela: 5% restantes três
minutos antes de uma renovação de 5 horas é bastante, enquanto 5% restantes seis
dias antes de uma renovação semanal não é. A janela mais atrasada decide. Um
limite para um único modelo, como um limite semanal do Fable, conta apenas para
esse modelo. Um perfil cobrado por uso conta como exatamente no ritmo, de modo
que uma assinatura com cota sobrando vem primeiro. Um perfil sem cota restante
e, depois dele, um sem relatório de cota vêm por último.
Em caso de empate, o próprio perfil da sessão principal vence. O `mj doctor` mostra, para
cada perfil, de onde vem a cota dele e que os subagentes podem usá-la.

Um subagente termina a tarefa entregando o relatório à sessão que o iniciou.
Suspender essa sessão para os subagentes dela e os remove, sem uma cópia de
recuperação própria deles; somente a sessão principal é salva.
O Mjolnir avisa quando um subagente ainda não entregou o relatório, porque o trabalho
que ele não relatou é perdido. A conversa de cada subagente parado continua
pesquisável pelo Histórico de sessões (`mj sessions --session <id>`). Quando a
sessão principal é retomada, o agente dela é informado sobre quais subagentes foram parados
e se cada um tinha entregado o relatório, para que possa iniciá-los novamente se
ainda precisar do trabalho deles. Consulte
[Sessões](/pt-br/sessions/#subagentes-e-suspensão).

## Perfis `[profiles.<id>]`

Cada perfil indica uma instalação ou conta de harness no controlador:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
# enabled = false
# context_window_bytes = 131072
# guardian_review_model = "newest-flash"
# models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]

[profiles.codex-work.environment]
# PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
# PROVIDER_SETTING = "value"
# PROVIDER_API_KEY = { from_secret = "PROVIDER_API_KEY" }
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | não | `true` | Os perfis desativados continuam configurados, mas não podem ser selecionados para novos trabalhos, login, importação, revisão, relatórios de cota nem inferência de modelo utilitário. As sessões em execução existentes continuam. |
| `kind` | enum de string | sim | nenhum | `codex`, `claude`, `kimi`, `grok`, `muse`, `open-code` (OpenCode), `dsh` ou `antigravity`. `deepseek`, o harness DeepSeek removido, falha ao carregar. Um perfil cujo tipo é `mimo`, o harness MiMo Code removido, é ignorado com um aviso quando a configuração é carregada e é removido do arquivo no próximo salvamento. |
| `home` | string de caminho | sim | nenhum | Diretório home do harness não vazio, do lado do controlador. Um caminho absoluto é fortemente recomendado. |
| `environment` | tabela de strings ou referências | não | vazio | Ambiente passado aos comandos do harness/perfil. Cada valor é uma string, `{ from_env = "NAME" }` ou `{ from_secret = "NAME" }`; consulte [Segredos](#segredos-secretstoml). As chaves não podem ficar em branco nem conter `=`. Um perfil do Codex cujo `config.toml` indica um provedor de modelos personalizado com `env_key` lê essa variável do ambiente com que o Mjolnir foi iniciado, a menos que ela esteja definida aqui; quando ela não está definida em nenhum dos dois, o perfil não pode iniciar, a configuração ainda é carregada e o `mj doctor` explica como fornecê-la. Um perfil do DSH obtém `DEEPSEEK_API_KEY` primeiro da chave salva no DSH (`.credentials.yaml` no diretório home dele), depois do ambiente com que o Mjolnir foi iniciado, depois do `.env` no diretório home dele e só então desta tabela. |
| `context_window_bytes` | inteiro | não | não definido (alternativa de `262144` bytes) | Orçamento conservador em bytes para a compactação de transcrições entre harness; quando definido, precisa ser de pelo menos `32768`. |
| `guardian_review_model` | string | não | não definido (`newest-flash`) | Qual modelo revisa as ações escaladas no modo guardião do Codex: `newest-flash`, `session` ou um slug do catálogo de modelos do provedor. Só é válido em um perfil do Codex cujo `config.toml` indica um provedor de modelos personalizado. Consulte [Perfis](/pt-br/profiles/#escolher-o-modelo-de-revisão-do-guardião). |
| `mjolnir_guardian` | booleano | não | `true` | Se o guardião do Mjolnir revisa as solicitações de permissão de ferramentas que chegam ao Mjolnir com as aprovações configuradas (quando `[guardian].enabled` também é `true`). Ele usa o classificador local quando ativado e depois um modelo utilitário direto configurado, com a revisão pelo ACP no harness e no modelo da sessão quando nenhum modelo utilitário está configurado. `false` envia as solicitações pendentes para o formulário de permissão da pessoa. Disponível em todos os perfis e aplicado às novas sessões. Consulte [Perfis](/pt-br/profiles/#desativar-o-guardião-do-mjolnir). |
| `codex_profile` | string | não | não definido | Sobreposição de perfil do Codex a partir do diretório home do perfil. |
| `claude_permission_mode` | enum de string | não | `"auto"` | Modo de permissão do Claude: `auto`, `accept-edits` ou `manual` nos destinos que mantêm as aprovações. |
| `load_balancing_may_consume_credits` | booleano | não | `false` | Permitir que um perfil de assinatura esgotado use créditos pagos na distribuição de carga. |
| `third_party_models` | booleano | não | `true` | Disponibilidade dos modelos de terceiros e do pool de cota do Antigravity. |
| `aws` | tabela | não | não definido | Configuração da função do Bedrock; veja abaixo. |
| `models` | array de strings | não | vazio (oferecer tudo) | Valores exatos de modelo, como `mj models --profile <id> --unrestricted` os lista, que o Mjolnir oferece a partir deste perfil nos seletores de modelo das sessões, nas escolhas de subagentes, nas vagas de revisão e em Configurar automaticamente. O modelo atual do perfil é sempre oferecido. As edições se aplicam sem nova descoberta. O `mj doctor` avisa quando um perfil anuncia mais de 50 modelos sem esta lista e sobre entradas que o perfil não anuncia. Consulte [Perfis](/pt-br/profiles/#limitar-os-modelos-que-um-perfil-oferece). |

A tabela opcional `[profiles.<id>.aws]` exige `role_arn` (string). Ela aceita `session_policy` (string JSON), `session_policy_arns` (array de strings, padrão vazio), `duration_seconds` (inteiro; quando não definido, usa o padrão da AWS) e `source_identity` (booleano, padrão `false`). Sem políticas, aplica-se a política de sessão do Bedrock integrada.

A variável de diretório home do harness do perfil não pode aparecer em
`environment`; defina `home` em vez disso. Essas variáveis são `CODEX_HOME`,
`CLAUDE_CONFIG_DIR`, `KIMI_CODE_HOME`, `GROK_HOME`, o `DSH_ACP_DATA_DIR` do DSH
e `XDG_CONFIG_HOME` para o Muse e o OpenCode. O Muse e o
OpenCode também reservam `XDG_DATA_HOME`; os diretórios home deles precisam
terminar em `/muse` e `/opencode`, respectivamente. Um perfil do DSH também não
pode definir `DSH_ACP_DSH_HOME` (o estado nativo do DSH
fica no diretório home do perfil), `DSH_ACP_SYSTEM_PROMPT` (coloque as
instruções em `AGENTS.md` no diretório home do perfil) nem
`DSH_ACP_PERMISSION_MODE` (o modo de permissão do destino decide isso); um
perfil que define qualquer uma delas falha ao carregar.
Outras
configurações do dsh-acp podem ir em
`environment`: `DEEPSEEK_BASE_URL` (padrão `https://api.deepseek.com`),
`DEEPSEEK_MODEL` (padrão `deepseek-flash`) e `DSH_ACP_MODELS` (padrão
`deepseek-flash,deepseek-v4-pro`).

Os perfis não selecionam executáveis do lado do destino. Todos os workers bare,
incluindo localhost, SSH e EC2, resolvem um ambiente de execução exato, na
versão fixada, a partir do cache gerenciado deles. O Mjolnir gerencia o
`@brokkai/dsh-acp@0.8.4` ali e o inclui nas imagens de sessão; um `dsh-acp`
compatível no `PATH` do destino pode ser reutilizado. O DSH precisa do Node.js
24.9 ou mais recente, e o Mjolnir fornece um Node.js 24.24.0 gerenciado quando
necessário.
Os contêineres usam o ambiente de execução fornecido pela imagem ou a
alternativa documentada do instalador. O comando `mj login` invoca o comando
canônico do harness do lado do controlador a partir do `PATH`.

Os perfis não aceitam `model` nem `reasoning_effort`. Use `/model` e `/effort`
ou `/config` dentro de uma sessão, ou configure os padrões do próprio harness no
diretório home dele. Por exemplo, o modelo padrão e o roteamento de provedores
do OpenRouter de um perfil do OpenCode ficam no `opencode.json` do diretório
home dele, que as sessões recebem sem alterações,
exceto por `permission`. Para
os arquivos de credenciais, as listas de permissões da preparação, as skills,
as cotas e as limitações dos harness, consulte
[Perfis e harness](/pt-br/profiles/).

## Servidores MCP `[mcp]`

`[mcp.servers.<name>]` adiciona um servidor MCP stdio a todas as sessões que o
Mjolnir inicia, além dos próprios servidores `mj-agents`, `mj-memory`,
`mj-review` e `mj-util` do Mjolnir. O nome é como cada harness agrupa as
ferramentas do servidor, por isso ele só pode usar letras ASCII, dígitos, `-` e
`_`, e não pode ser um desses quatro nomes reservados.

```toml
[mcp.servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp.servers.linear]
command = "npx"
args = ["-y", "mcp-remote", "https://mcp.linear.app/mcp"]
env = { LINEAR_API_KEY = { from_secret = "LINEAR_API_KEY" } }
```

`command` é obrigatório e é resolvido no destino da sessão, e não na máquina
que edita a configuração. `args` é opcional. `env` aceita as mesmas formas
literal, `{ from_env = "NAME" }` e `{ from_secret = "NAME" }` que o ambiente de
um perfil (consulte [Segredos](#segredos-secretstoml)).

O mesmo servidor é entregue pelo ACP ao Codex, DSH, OpenCode, Grok, Muse e
Antigravity, e gravado no `.claude.json` preparado ou no `mcp.json` do Kimi
para esses dois harness. Os subagentes e os filhos revisores o recebem porque
as inicializações deles usam a mesma lista. Um servidor configurado não
pertence ao Mjolnir: o Mjolnir não adiciona nenhuma regra de aprovação nem
permissão do Antigravity para ele, então as perguntas normais do harness se
aplicam.

`mj mcp add`, `mj mcp list` e `mj mcp remove` editam esta seção. As novas
sessões recebem um servidor automaticamente; uma sessão em execução precisa de
`mj restart <session>`, e uma parada precisa de `mj resume <session>`. Um
servidor precisa estar instalado no destino da sessão: uma sessão em contêiner
ou via SSH não vê um comando que existe apenas no host. Os transportes HTTP e
SSE ainda não são configurados aqui.

## Segredos `secrets.toml`

O `config.toml` é copiado para instâncias isoladas, colado em relatórios de
bugs e lido por agentes que diagnosticam uma configuração. Uma credencial
gravada nele como string simples viaja junto. Mantenha as credenciais fora dele
escrevendo uma referência em vez de um valor em qualquer tabela `environment`:

```toml
[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
GITHUB_TOKEN = { from_env = "GITHUB_TOKEN" }
```

| Forma | Valor passado ao harness |
| --- | --- |
| `"text"` | O texto como foi escrito. |
| `{ from_secret = "NAME" }` | A entrada `NAME` do `secrets.toml` ao lado deste `config.toml`. |
| `{ from_env = "NAME" }` | A variável `NAME` no ambiente do processo que lê a configuração: o daemon, para as sessões; a CLI ou a TUI, para os próprios comandos delas. Inicie o daemon com a variável definida ou use `from_secret`. |

O `secrets.toml` é uma tabela plana de valores string, no mesmo diretório que o
`config.toml`, de modo que cada `--instance` tem o próprio, e copiar uma
configuração nunca copia um segredo:

```toml
DEEPSEEK_API_KEY = "sk-..."
```

Torne-o legível apenas por você (`chmod 600 secrets.toml`). As referências são
resolvidas quando a configuração é lida. Uma entrada que indica uma variável ou
um segredo ausente não impede o carregamento da configuração: o perfil ou o
destino que a contém não pode iniciar até que o valor exista, as sessões dele
são recusadas com a entrada e o arquivo indicados, e o `mj doctor` informa isso.
Salvar uma configuração grava a referência de volta como foi escrita, nunca o
valor que ela representava.
O `mj doctor` avisa sobre um `secrets.toml` que outros usuários conseguem ler e
sobre qualquer valor de ambiente escrito como texto simples com um nome que
sugere uma credencial, como `*_API_KEY` ou `*_TOKEN`.

Uma configuração que usa uma referência precisa de um Mjolnir que a entenda;
um build mais antigo informa a entrada como um tipo inválido. As strings
simples continuam funcionando em todos os lugares.

## Token do GitHub das sessões `[github]`

Use `mj new --no-github-credentials` para negar a autenticação do GitHub a uma
sessão e a todos os filhos dela no Mjolnir, incluindo oráculos e revisores. O
payload de criação da API e a ferramenta `spawn_worker` dos filhos aceitam
`no_github_credentials: true`.
Um filho também pode recusar individualmente; ele não pode desfazer a recusa da
sessão principal.
Essa escolha é salva com a sessão e sobrevive a reinicializações, retomadas e a
Mover.
`--no-github-events` controla de forma independente a entrega do observador.

Para negar as credenciais por padrão às novas sessões desta instância:

```toml
[github]
session_credentials = false
```

Alterar esse padrão não altera as sessões existentes. Os workers que recusaram
não recebem nenhuma variável de ambiente nem arquivo de token do GitHub, recusam
as atualizações de token e usam configurações separadas e não autenticadas do
`gh` e do Git. O nome e o e-mail do autor do Git continuam disponíveis. Os
repositórios públicos e os dados da API ainda podem ser lidos de forma anônima.
Um destino bare compartilha os arquivos legíveis da conta Unix; essa
configuração não isola o sistema de arquivos nem impede o uso deliberado de
outras credenciais nessa conta. Um filho também compartilha o sistema de
arquivos da sessão principal.
O daemon ainda pode autenticar o próprio provisionamento de repositórios sem
passar a credencial ao worker.


Defina um arquivo de token do lado do controlador para dar às sessões um PAT do
GitHub dedicado em vez do login da GitHub CLI do host:

```toml
[github]
session_token_path = "~/.secrets/gh_agents_pat"
```

O caminho precisa ser absoluto ou começar com `~/`; ele é lido no host do
daemon.
O arquivo contém apenas o token, opcionalmente seguido de uma quebra de linha.
O token nunca é gravado na configuração nem nos pontos de controle. Um arquivo
configurado que não pode ser lido ou validado informa um erro em vez de recorrer
a uma credencial mais ampla.

Essa substituição tem precedência sobre os tokens de sessão do GitHub App e
sobre a busca de `GH_TOKEN`, `GITHUB_TOKEN` ou `gh auth token` no host. Ela se
aplica às sessões bare locais, SSH, EC2, em contêiner local, em contêiner remoto
e de subagentes. Cada inicialização, reinicialização e retomada lê o conteúdo
mais recente do arquivo. A sincronização comum de credenciais também pode
atualizar as sessões em execução, normalmente em até 60 segundos. Os
contêineres continuam recebendo a credencial selecionada como `GH_TOKEN` na
criação.
Remover a configuração restaura a seleção anterior de credenciais do App/host.
O login da GitHub CLI do host e os tokens do App explícitos do
`mj github-token` não mudam.

## GitHub App `[github.app]`

Um GitHub App opcional pode fornecer tokens de instalação para repositórios de
bundle privados sem colocar um token de usuário de longa duração no ambiente do
daemon. O daemon lê a chave privada PEM do App no host controlador. A chave
e os tokens de instalação não são armazenados no banco de dados nem nos pontos
de controle das sessões.
Sem esta seção, o Mjolnir continua usando `GH_TOKEN`, `GITHUB_TOKEN` ou
`gh auth token` como antes.

```toml
[github.app]
app_id = 1234
private_key_path = "/home/me/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

`app_id` é o ID do GitHub App, e `private_key_path` indica a chave privada RSA
PEM dele no host controlador. A tabela opcional `installations` associa logins
de donos no GitHub (organizações ou usuários) a IDs de instalação. Os donos que
não estão listados ali são descobertos pela API do GitHub e mantidos em cache
pelo daemon. Encontre o ID de instalação na página de configurações do App
instalado.

`session_permissions` e `token_permissions` são tabelas opcionais que associam nomes de permissões do GitHub a `"read"` ou `"write"`. Elas solicitam a concessão completa para os tokens de sessão e para o `mj github-token`, respectivamente; quando ausentes, a concessão completa da instalação é usada.

Cada sessão gerenciada só pode usar repositórios de uma única instalação do
App. Um bundle que se resolve em várias instalações é rejeitado quando a sessão
é criada. Os tokens do App são atualizados antes de se aproximarem da expiração
e são entregues às sessões remotas/em contêiner em execução durante a
sincronização de credenciais. As sessões bare locais também recebem atualização
periódica quando as credenciais de sessão estão configuradas.

Consulte [Credenciais do GitHub App](/pt-br/github-app/) para criar um App e
configurar as permissões de repositório dele.

## Imagens publicadas `[images]`

`repository` é uma string opcional com o namespace do registro. `bundles` é uma tabela que associa IDs de bundles a tabelas de strings de plataforma para referência de imagem; o `mj image build` grava essas atribuições.

As chaves descontinuadas `runtime` e `prefer` de `[quota]` são aceitas e ignoradas, e depois descartadas ao salvar. Consulte [uso e cota](/pt-br/usage-and-quota/).

## Bundles `[bundles.<id>]`

Um bundle é um conjunto não vazio de repositórios. O repositório principal se
torna o diretório de trabalho do agente; os outros repositórios são raízes
adicionais do espaço de trabalho.

```toml
[bundles.bifrost-dev]
primary_repo = "app"
cpus = "16"
memory = "16g"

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

Campos do bundle:

| Campo | Tipo TOML | Obrigatório | Validação e comportamento |
| --- | --- | --- | --- |
| `primary_repo` | string | sim | Precisa corresponder exatamente a um `id` de repositório deste bundle. |
| `repositories` | array de tabelas | sim | Precisa conter pelo menos um repositório. |
| `cpus` | string | não | Não definido. A quantidade padrão de CPUs do contêiner para as sessões deste bundle, por exemplo `"16"`. Defina `cpus` e `memory` juntos ou nenhum dos dois. |
| `memory` | string | não | Não definido. A memória padrão do contêiner para as sessões deste bundle, por exemplo `"16g"`. Defina `cpus` e `memory` juntos ou nenhum dos dois. |

Campos do repositório:

| Campo | Tipo TOML | Obrigatório | Validação e comportamento |
| --- | --- | --- | --- |
| `id` | string | sim | ID válido e único dentro do bundle. |
| `github` | string | exatamente uma origem | URL Git de rede ou abreviação do GitHub; não pode ser combinado com `local`. |
| `local` | string de caminho | exatamente uma origem | Caminho Git absoluto do lado do controlador, usado para resolver os remotos de rede dele; não pode ser combinado com `github`. |
| `destination` | string de caminho | sim | Caminho relativo não vazio abaixo do espaço de trabalho do destino; sem componentes `.` ou `..`. |

A chave `github` aceita URLs HTTP(S), SSH, SSH no estilo scp e `git://` em
qualquer host, além da abreviação `owner/repository` do GitHub. As origens não
podem conter espaços em branco nem começar com `-`. O Mjolnir remove as
informações de usuário HTTP antes de salvar, mantém os nomes de usuário SSH e
usa a URL salva para fetch e push. Os repositórios privados fora do GitHub
ainda não têm um caminho para credenciais em contêineres. Um caminho `local` é
inspecionado para obter essa configuração; os commits locais, as alterações
preparadas, as alterações não preparadas e os arquivos não rastreados dele são
excluídos de um clone isolado. Os destinos dos repositórios não podem ser
iguais, ancestrais nem descendentes uns dos outros.

Os bundles são usados pelas sessões em contêiner e EC2. As novas sessões bare
selecionam um diretório existente em vez disso: um diretório bare local pode ser
uma pasta simples, enquanto um diretório bare via SSH precisa ser um projeto Git
com commits. `git_ref` não é mais aceito; remova-o e use a branch padrão do
remoto de origem. Consulte
[Espaços de trabalho e bundles](/pt-br/workspaces-bundles/) para os remotos de
rede, os clones isolados e a memória do projeto.

## Máquinas `[machines.<id>]`

Uma máquina é um host em que as sessões são executadas: este computador ou um
host SSH, incluindo um host EC2 criado com `mj ec2 create`. Ela é dona dos detalhes de conexão, do
diretório remoto do espaço de trabalho usado pelos ambientes de execução bare e
do cache de compilação mbx compartilhado por todos os ambientes de execução
nela.

A máquina `local` é este computador. Ela sempre existe, então um arquivo só a
indica quando ela tem uma configuração própria.

| Campo | Tipo TOML | Obrigatório | Padrão | Valores aceitos |
| --- | --- | --- | --- | --- |
| `kind` | enum de string | sim | nenhum | `local` ou `ssh`. Somente o ID `local` pode ter `kind = "local"`. |

### `local`

```toml
[machines.local]
kind = "local"

[machines.local.build_cache]
max_size = "50GiB"
```

A única configuração é o cache de compilação compartilhado descrito abaixo.
Omita a tabela inteira para usar os padrões próprios desta máquina.

### `ssh`

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
identity_file = "/home/me/.ssh/mjolnir"
extra_args = ["-o", "ServerAliveInterval=30"]
workspace_prefix = ".local/share/hel/workspaces"
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `host` | string | sim | nenhum | Host OpenSSH ou alias da configuração; não pode ficar em branco nem conter espaços em branco. |
| `user` | string | não | não definido (padrão do SSH/da configuração) | Não pode ser vazio, conter espaços em branco nem conter `@`. |
| `identity_file` | string de caminho | não | não definido (padrão do SSH/da configuração) | Caminho da chave privada passado ao SSH; não precisa ser absoluto. |
| `extra_args` | array de strings | não | vazio | Argumentos OpenSSH adicionais, passados em ordem. |
| `os` | string | não | `"posix"` | `"windows"` marca um host Windows cujo shell padrão do OpenSSH é o `cmd.exe`. Somente um ambiente de execução bare pode ser executado nele, diretamente em uma cópia de trabalho selecionada (sem clone gerenciado, barreira de revisão, sandbox do Git nem ferramentas MCP do Mjolnir); todos os outros tipos de ambiente de execução na máquina são recusados. Ponto de controle, suspensão, retomada e Mover ainda não são compatíveis ali. |
| `workspace_prefix` | string de caminho | não | `".local/share/hel/workspaces"` | Prefixo do caminho de ciclo de vida e limpeza por sessão para os ambientes de execução bare nesta máquina. Ele não seleciona nem realoca o projeto Git remoto. Pode ser relativo ao diretório home ou absoluto de forma segura. |

`host` e `user` são combinados como `user@host`; coloque apenas o host ou o
alias em `host`. `workspace_prefix` não pode ser vazio, `/`, `.`, `~`/`~/`
sozinhos nem conter `..`. Um `~/` inicial em um caminho mais longo é
interpretado em relação ao diretório home de login remoto.

Duas máquinas não podem descrever a mesma conexão SSH; uma máquina é um único
host.

### Hosts EC2 persistentes

`mj ec2 create <instance-type> --zone <zone> --cpus <count> --memory-gib <GiB>` provisiona uma máquina SSH com um
destino Podman. `mj ec2 list --region <region>` lista os hosts, e
`mj ec2 destroy <name> --region <region>` remove um deles. As instâncias
sobrevivem às sessões.
O antigo tipo de máquina `aws-ec2` só é lido para registros históricos e não
pode iniciar sessões. Use [AWS EC2](/pt-br/aws/) para as opções de comando e de
armazenamento.

As sessões em execução publicam pontos de controle ao vivo incrementais no armazenamento local `session-mirrors/` do daemon na conexão do worker, no fim de um turno, em alterações de referência ou commit do Git, no aviso de interrupção do EC2 Spot e na suspensão explícita. O trabalho posterior ao último espelho publicado ainda pode ser perdido se o destino desaparecer.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contém arquivos temporários grandes, evidências e recibos. Ele é excluído do Git e dos espelhos de pontos de controle do daemon. Mover para outra máquina o transfere diretamente; Suspender o descarta após a confirmação de descarte do keep.

Em destinos EC2 Spot, `.mj/keep` é sincronizado com o S3 por padrão; em outros destinos EC2, ative com `keep_s3 = true` (a configuração do destino EC2; Automático a ativa no Spot) ou `mj ec2 create --keep-s3`. O bucket padrão, `mj-keep-<account-id>-<region>`, é criado quando necessário com acesso público bloqueado, criptografia AES-256 padrão, versionamento desativado e uma regra para cancelar uploads multipart incompletos após um dia. Altere-o com `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` ou `--keep-bucket off` para desativar a sincronização, inclusive no Spot.

O daemon assina previamente URLs de curta duração com suas credenciais AWS e as envia pelo relay SSH; não é necessária uma função do IAM para a instância. O worker envia os arquivos alterados diretamente ao S3 na conexão, no fim de um turno, em alterações de referência ou commit do Git e em avisos de interrupção Spot, usando uploads multipart acima de 16 MiB; o daemon conclui esses uploads e exclui as chaves removidas. Após a perda do host EC2, a substituição automática ou `mj resume` em qualquer destino baixa os arquivos salvos e verifica seu SHA-256 antes de iniciar o worker. Uma falha no download ou na verificação interrompe Retomar antes do início do worker, impedindo que um diretório vazio sobrescreva o S3. A barreira após a perda do Spot preserva o prefixo; Suspender ou Destruir intencionalmente, ou Mover para um destino sem a mesma configuração de keep no S3, exclui o prefixo da sessão e os uploads multipart incompletos.

### Cache de compilação `[machines.<id>.build_cache]`

As sessões Linux locais/SSH sem isolamento e as sessões Podman/Docker
compartilham, por padrão, os caches de compilação nativos do Go, Gradle, Turbo,
Nx e Bazel. O Mjolnir detecta as ferramentas pelos manifestos na raiz da cópia
de trabalho; ele não adota nem instala um sistema de build. Os caches nativos
não exigem o mbx. Defina `enabled = false` para desativar a configuração de
cache do Mjolnir para as novas sessões na máquina. Os contêineres existentes
mantêm as montagens registradas até serem recriados.

Rust e C/C++ também usam o mbx 1.22.0 ou mais recente da máquina. O mbx em
contêiner precisa de um host Linux e de um sistema de arquivos local com
reflinks; instale-o ou faça upgrade dele em
**Configurações › Configuração › Máquinas**. Os builds Rust sem isolamento
mantêm a configuração existente do Cargo no host. Em projetos C/C++,
inicializadores privados de `cmake`, `make`, `gmake` e `ninja` usam `mbx exec`,
incluindo a etapa de configuração do CMake.
Em projetos Autoconf, execute `mbx exec ./configure` para que a configuração
registre os inicializadores de compilador em cache antes de executar `make`.
Cada sessão copia o executável do host para `mbx` no próprio diretório de
worker, e o contêiner tira um snapshot da configuração do mbx do host no próprio
diretório de controle; a montagem do cache compartilhado não guarda nenhum dos
dois. O Mjolnir verifica a cópia no contêiner antes de adicionar os
inicializadores marcados do Cargo e do `mbx`. Ambos são atualizados quando o
worker da sessão é iniciado, passa por upgrade ou é restaurado, sem interromper
os processos em execução.
Nas Configurações, abra **Máquinas → [máquina] → Caches de compilação** ou
pesquise por **mbx**, **cache** ou **cache de compilação**. A linha da máquina
mostra o estado configurado e o orçamento total; abri-la resolve os padrões
reais do host e informa eventuais limitações de compatibilidade. Consulte
[Destinos de contêiner](/pt-br/containers/) para os pré-requisitos do cache.

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `enabled` | booleano | não | ativado para as ferramentas compatíveis e os sistemas de arquivos locais | `false` executa as sessões nesta máquina sem o cache. |
| `tools_directory` | string de caminho | não | `~/.cache/mjolnir/build` na máquina | Caminho absoluto em um sistema de arquivos local para Go, Gradle, Turbo e Bazel. Independente do diretório e do orçamento do mbx. |
| `directory` | string de caminho | não | o diretório de cache nativo do mbx do host | Precisa ser absoluto. É um caminho nessa máquina, e não no controlador. As novas sessões usam o diretório informado pelo mbx nativo; um mbx ausente ou antigo demais não recebe um cache alternativo. |
| `max_size` | string | não | a configuração nativa do mbx do host | Um tamanho do mbx, como `100GiB`. Configure os limites na máquina com o mbx. |

O Go compartilha o `GOCACHE` e adiciona `-trimpath` a `GOFLAGS`, o que torna as
chaves de cache dos pacotes independentes dos caminhos das cópias de trabalho.
As substituições explícitas de ambiente, incluindo `-trimpath=false`,
prevalecem. O Gradle usa um diretório home de usuário privado para cada cópia de
trabalho e compartilha apenas as saídas das tarefas. As propriedades de usuário
e os scripts de inicialização existentes são preservados; as configurações de
cache do repositório e `--no-build-cache` continuam se aplicando.
O Turbo usa um `TURBO_CACHE_DIR` por projeto. Os inicializadores do
Bazel/Bazelisk adicionam um arquivo rc privado com `build --disk_cache=...`; as
flags explícitas de linha de comando têm precedência, e
`--ignore_all_rc_files` também desativa essa configuração.

O Nx 23.2 ou mais recente gerencia o compartilhamento coordenado de artefatos e
do banco de dados em `~/.nx` do host. O Mjolnir monta esse diretório real em
`HOME/.nx` do contêiner; o estado específico da cópia de trabalho continua
privado. A imagem padrão usa `HOME=/home/hel`; as imagens Docker personalizadas
com outro diretório home precisam declarar `HOME` no ambiente do destino delas.
As substituições de cache do Nx existentes continuam intactas e podem recusar o
compartilhamento automático do Nx. As versões mais antigas do Nx precisam de um
upgrade para compartilhar entre clones independentes. O Mjolnir nunca desativa
a validação de cache do Nx.

Esses caches reutilizam saídas concluídas. Cada ferramenta gerencia a própria
retenção e o próprio bloqueio; as configurações de tamanho e do agendador do mbx
não limitam os caches nativos. Os caches de tarefas exigem entradas e saídas
declaradas corretamente no repositório. Os armazenamentos de cache persistem
quando uma sessão é destruída. Os caches privados de dependências do Gradle não
são compartilhados entre contêineres.

A tabela opcional `scheduler` controla o agendador de compilação compartilhado
do mbx:

```toml
[machines.builder.build_cache.scheduler]
cpus = 8
memory = "24GiB"
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `scheduler.cpus` | inteiro | não | não definido (o mbx usa as CPUs lógicas visíveis para ele) | Precisa ser um inteiro positivo. Define o pool de vagas de compilação de toda a máquina, compartilhado por todas as compilações. |
| `scheduler.memory` | string | não | não definido (o mbx usa 85% da memória detectada, limitada por um limite de cgroup do Linux) | Um tamanho do mbx, como `24GiB`, `24GB` ou `1.5GiB`, ou `none` para desativar a ponderação por memória. Este é um orçamento compartilhado de admissão de compilações, e não um limite rígido de memória. |

O mbx compartilha esse pool entre compilações independentes na máquina. O
trabalho do compilador usa vagas de acordo com a demanda de memória estimada,
de modo que uma compilação pode usar mais de uma vaga. Configure os valores do
agendador na configuração do mbx do host; o Mjolnir não instala um mbx privado
nem cria uma configuração de cache alternativa.

Uma seção com todos os campos sem definir equivale a não ter seção nenhuma.

A versão 14 remove a opção global de cache de compilação. As configurações mais
antigas com `[build_cache] enabled = false` são carregadas com o cache
desativado explicitamente em todas as máquinas locais e SSH existentes,
incluindo a `local` implícita. Isso preserva a antiga substituição global mesmo
quando uma máquina solicitava o cache explicitamente. O próximo salvamento grava
essas configurações das máquinas e remove a seção global. As máquinas
adicionadas depois usam o padrão ativado normal.

#### Cache de compilação compartilhado no Nitro

As sandboxes Nitro mantêm um cache mbx local ao convidado. Defina
`remote = "s3://bucket/prefix"` em `[machines.<id>.build_cache]` para ler o
cache da CI confiável. O `remote_region` opcional tem como padrão a região do
host Nitro. Os novos hosts podem usar
`mj ec2 create --runtime nitro --cpus <count> --memory-gib <GiB> --mbx-remote s3://bucket/prefix`, com o
`--mbx-remote-region` opcional, para criar ou reutilizar e anexar o perfil de
instância.
Para um host existente, use `aws ec2 associate-iam-instance-profile` e defina
as chaves de configuração. Uma função anexada manualmente precisa tanto de
`s3:GetObject` restrito ao prefixo do cache quanto de `s3:ListBucket`
incondicional no bucket do cache, para que objetos ausentes possam ser
distinguidos de falhas de acesso. O proxy não atende solicitações de listagem
do bucket. Use o `mj doctor` para verificar o remoto.

O namespace tem como padrão o `owner/repository` do GitHub, preservando as
maiúsculas e minúsculas de `github`. Defina `mbx_namespace` em um repositório de
bundle para substituí-lo ou para ativar um repositório sem origem no GitHub. O
namespace do repositório principal é o padrão do convidado ou, se o principal
não tiver nenhum, o primeiro namespace disponível. O convidado pode ler todos
os namespaces do bundle dele. O proxy usa a função da instância do host e só
atende leituras no link privado entre convidado e host. O mbx avisa que esse
salto em HTTP simples não protege o tráfego contra leitura ou modificação em
trânsito.

Conceda gravações no S3 apenas à CI confiável. No GitHub Actions, execute o
build de alimentação apenas nos pushes para a branch padrão protegida e
restrinja a política de confiança OIDC da AWS ao repositório, à ref da branch e
a `event_name:push`, usando um subject personalizado. O ambiente de CI usa:

```yaml
env:
  MBX_REMOTE_URL: s3://bucket/prefix
  MBX_REMOTE_NAMESPACE: ${{ github.repository }}
```

Consulte [Cache de compilação compartilhado no Nitro](/pt-br/project-environments/#cache-de-compilação-compartilhado-no-nitro)
para a configuração do job e da confiança do IAM.

## Ambientes de execução `[targets.<id>]`

Um ambiente de execução diz como uma sessão é executada em uma máquina: uma
cópia de trabalho bare, Podman, Docker ou o `container` da Apple. Todo ambiente
de execução exige um `kind` e indica a máquina em que é executado; `machine` tem
`local` como padrão e é omitido do arquivo quando é `local`.

| Campo | Tipo TOML | Obrigatório | Padrão | Valores aceitos |
| --- | --- | --- | --- | --- |
| `kind` | enum de string | sim | nenhum | `bare`, `podman`, `docker`, `apple-container` ou `nitro`. |
| `machine` | string | não | `"local"` | O ID de uma entrada `[machines.<id>]` ou `local`. |
| `enabled` | booleano | não | `true` | `false` mantém o ambiente de execução configurado, mas fora de todos os seletores; a inicialização, a retomada e a movimentação o recusam, e as sessões em execução continuam. Gravado somente quando `false`. A detecção nunca adiciona um tipo que a máquina dele já tem configurado, ativado ou não. |

O Mjolnir verifica o que existe quando o dashboard inicia e sempre que o seletor
de nova sessão ou de retomada é aberto: este computador diretamente e cada
máquina SSH com uma única chamada SSH. Ele adiciona cada tipo de ambiente de
execução que uma máquina passa a executar e deixa fora dos seletores qualquer
ambiente de execução que deixou de existir, indicando-o abaixo da lista.
A versão 19 adicionou `enabled`; os builds mais antigos recusam um arquivo da
versão 19.

`permissions` só é válido em `bare`; defini-lo em outro ambiente de execução é
um erro. As configurações de cache de compilação só são válidas em uma máquina;
defini-las em um ambiente de execução é um erro.

### `bare`

```toml
[targets.localhost]
kind = "bare"
```

```toml
[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `permissions` | enum de string | não; aceito somente em uma máquina SSH | `"guardian"` | `guardian` preserva as aprovações do harness; `yolo` desativa as verificações da sandbox e as verificações de aprovação. Com `yolo`, o Muse também é executado sem verificações de permissão. Defini-lo em `local`, onde o harness mantém as aprovações configuradas, é um erro. |

O assistente de nova sessão pede um diretório de projeto absoluto existente na
máquina do ambiente de execução. Um diretório bare local pode ser uma pasta
simples e não exige Git. Em `local`, os harness compatíveis mantêm as
aprovações configuradas porque não há limite de contêiner ou de instância; o
guardião do Muse é a revisão automática do muse-acp, consulte
[Limitações dos harness](/pt-br/profiles/#limitações-dos-harness). Em uma máquina
SSH, o assistente pede separadamente um diretório Git remoto absoluto
existente; quando **Criar uma cópia de trabalho isolada** está marcado na
revisão final, a nova cópia de trabalho é criada abaixo da árvore `.mj/clones/`
do próprio repositório. Para hosts EC2, o `mj ec2 create` configura um ambiente
de execução Podman persistente. Consulte
[SSH e SSH Podman](/pt-br/ssh/) e [AWS EC2](/pt-br/aws/).

A revisão precisa de uma cópia de trabalho Git com commits para capturar as
alterações. Uma sessão em um diretório local sem isso é criada com a revisão
desativada para essa sessão, e o `mj new` exibe um aviso dizendo isso; o
`/review` explica que não consegue capturar alterações.
O Git 2.39.5 ou mais recente é necessário no controlador e nos destinos bare via
SSH. O `mj doctor` verifica os dois locais. A revisão antes do push não consegue
revisar trabalho mesclado quando o Git é mais antigo.

### Campos comuns de contêiner

`podman`, `docker`, `apple-container` e `nitro` aceitam os mesmos campos de
contêiner.

| Campo | Tipo TOML | Obrigatório | Padrão | Validação e comportamento |
| --- | --- | --- | --- | --- |
| `image` | string | não | a imagem do projeto ou `ghcr.io/brokkai/mjolnir/session-base:latest` | Uma referência não vazia fixa a imagem da sessão. |
| `pull_policy` | enum de string | não | `"auto"` | `auto`, `always`, `newer`, `missing` ou `never`. |
| `platform` | string | não | não definido (seleção pelo ambiente de execução) | Plataforma da imagem, como `linux/amd64` ou `linux/arm64`; também determina a arquitetura de worker necessária quando é reconhecível. |
| `cpus` | string | não | não definido (sem substituição do modelo) | Valor de CPU do ambiente de execução, por exemplo `"8"`. A seleção por sessão pode substituí-lo. Consulte a precedência de tamanhos abaixo. |
| `memory` | string | não | não definido (sem substituição do modelo) | Valor de memória do ambiente de execução, por exemplo `"32g"`. A seleção por sessão pode substituí-lo. Consulte a precedência de tamanhos abaixo. |
| `memory_hard_limit` | booleano | não | false no Docker e no Podman, true nos Apple containers e no Nitro | Exigir um orçamento conhecido com RAM suficiente para iniciar um contêiner. O Nitro usa um pool de memória fixo e exige que essa configuração continue ativada. |
| `environment` | tabela de strings ou referências | não | vazio | Ambiente colocado dentro do contêiner do destino. Os valores aceitam as mesmas formas que os de um perfil; consulte [Segredos](#segredos-secretstoml). As chaves não podem ficar em branco nem conter `=`. |
| `workspace_storage` | tabela | não | `{ kind = "podman-volume" }` | O Podman aceita todas as variantes. O Docker e o Apple container rejeitam variantes que não sejam a padrão. |

O tamanho do contêiner de uma sessão vem da primeira destas opções que se
aplicar: um tamanho informado para essa sessão (uma flag ou o seletor de
tamanho), os `cpus` e a `memory` do bundle, os `cpus` e a `memory` do destino
acima, o tamanho salvo por último para o host e, por fim, 4 CPUs e 8 GiB. O
resultado é limitado ao que o host informa.
Um tamanho de bundle ou de destino precisa dos dois campos definidos; um tamanho
salvo para o host nunca substitui um tamanho escrito neste arquivo.

O esquema verifica se `image` não está em branco, mas deixa a sintaxe de CPU,
memória e plataforma para o ambiente de execução selecionado. Uma chave que uma
tabela de destino não usa é ignorada, e o log do daemon a nomeia uma vez. O
`environment` do perfil e o `environment` do destino são diferentes: os valores
do perfil configuram o harness e os comandos do perfil, enquanto os valores do
destino se tornam variáveis de ambiente do contêiner.

Comportamento das políticas de pull:

- `auto` parte de uma imagem existente e só faz o pull quando ela está ausente.
  O daemon atualiza em segundo plano as tags móveis elegíveis para Podman,
  Docker e Apple container.
  As tags com versão, as referências por digest e as imagens locais continuam
  fixadas ou em cache.
  O Apple container resolve `auto` durante o provisionamento.
- `always` e `newer` solicitam uma atualização no momento da inicialização; o
  Docker trata `newer` como `always` porque não tem um modo distinto apenas para
  versões mais novas.
- `missing` só faz o pull quando não existe nenhuma cópia local.
- `never` exige uma cópia local.

A tabela de armazenamento do espaço de trabalho do Podman pode ser escrita em
linha:

```toml
workspace_storage = { kind = "podman-volume" }
# workspace_storage = { kind = "container-layer" }
# workspace_storage = { kind = "host-helper", root = "/srv/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-workspace-helper"] }
```

O `kind` da tabela em linha é um enum de string obrigatório:

| Valor de `kind` | Campos adicionais e tipos TOML | Validação e comportamento |
| --- | --- | --- |
| `podman-volume` | nenhum | Padrão; um volume Podman nomeado sustenta `/workspace`. |
| `container-layer` | nenhum | Armazena `/workspace` na camada descartável do contêiner. |
| `host-helper` | `root` (string de caminho), `helper` (array de strings) | Os dois campos são obrigatórios. `root` precisa ser absoluto. `helper` precisa conter pelo menos um argumento não vazio. O helper é dono do ciclo de vida do armazenamento no host. |

Consulte [Destinos de contêiner](/pt-br/containers/) e
[Imagens personalizadas](/pt-br/custom-images/) para o comportamento dos
ambientes de execução.

### `podman`

```toml
[targets.podman]
kind = "podman"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"
workspace_storage = { kind = "podman-volume" }

[targets.podman.environment]
EXAMPLE = "value"
```

Todos os campos comuns de contêiner são aceitos, e `workspace_storage` aceita
as três variantes do Podman. Um destino Podman local executa o Podman sem root
no Linux, incluindo o WSL2, e no Windows nativo pela conexão sem root de uma máquina Podman. No macOS, use o Docker ou o Apple container. Em uma
máquina SSH Linux, o contêiner e qualquer volume do espaço de trabalho ficam
nesse host, de modo que as origens dos diretórios complementares são caminhos
nele, e não no controlador. Ele sempre executa o harness sem restrições dentro
do limite do contêiner. Consulte
[Podman](/pt-br/podman/) e [SSH e SSH Podman](/pt-br/ssh/).

```toml
[targets.remote-podman]
kind = "podman"
machine = "builder"
```

### `docker`

```toml
[targets.docker]
kind = "docker"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.docker.environment]
EXAMPLE = "value"
```

Todos os campos comuns são aceitos, exceto um `workspace_storage` diferente do
padrão, nesta máquina ou em uma máquina SSH. Consulte [Docker](/pt-br/docker/).

### `apple-container`

```toml
[targets.apple]
kind = "apple-container"
pull_policy = "auto"
platform = "linux/arm64"
cpus = "8"
memory = "32g"

[targets.apple.environment]
EXAMPLE = "value"
```

Todos os campos comuns são aceitos, exceto um `workspace_storage` diferente do
padrão. Com `machine = "local"`, o contêiner é executado neste Mac; com uma
máquina `ssh`, ele é executado nesse Mac remoto com Apple silicon, que precisa
ter o macOS 26 ou mais recente. Consulte
[Apple container](/pt-br/apple-container/).

### `nitro`

```toml
[machines.ec2]
kind = "ssh"
host = "ec2-host.example.com"

[targets.nitro]
kind = "nitro"
machine = "ec2"
cpus = "4"
memory = "8g"
```

Uma sessão é executada na própria microVM Firecracker (uma AWS Nitro Sandbox)
em um host EC2 acessado via SSH; `machine` precisa indicar uma máquina `ssh`, e
`mj ec2 create --runtime nitro` grava as duas tabelas. Todos os campos comuns
são aceitos, exceto um `workspace_storage` diferente do padrão, mas uma sandbox
não pode anexar diretórios do host nem compartilhar o cache de compilação mbx do
host: uma sessão que os solicita inicia sem eles e informa isso. A RAM é um
limite rígido, retirado do pool de memória que o host reservou na
inicialização.

Crie as imagens Nitro para a arquitetura do host. A sessão é executada como
root no convidado. O host faz o pull com o crane como root. Para um registro
privado, entre com
`ssh host sudo crane auth login <registry> -u <user> --password-stdin`,
substituindo o host, o registro e as credenciais.

O `mj ec2 create` pré-aquece a imagem base e as imagens de bundle atribuídas à
plataforma do host. Depois de uma atualização bem-sucedida, o host Nitro
recupera as imagens obsoletas e mantém os discos usados pelas sandboxes
mantidas e pelas substituições de raiz preparadas.

### Arquivos gravados antes da versão 12

Antes da versão 12, uma única tabela `[targets.<id>]` fundia a máquina e o
ambiente de execução, com tipos chamados `local-bare`, `local-podman`,
`local-docker`, `apple-container`, `ssh-bare`, `ssh-podman`, `ssh-docker` e
`aws-ec2`.
O Mjolnir ainda lê um arquivo assim quando a `version` dele é 11 ou inferior:
ele deriva as máquinas, move o `build_cache` de cada contêiner para a máquina
que é dona dele e grava o novo formato no próximo salvamento. Um arquivo que
diz `version = 12` ou posterior precisa usar os novos tipos; um antigo é
recusado com a grafia a ser escrita em seu lugar.

## Exemplo compacto completo

Este exemplo contém as seções de que a maioria das instalações precisa.
Adicione outros tipos de máquina e de ambiente de execução a partir dos
exemplos acima, em vez de misturar campos entre variantes.

```toml
version = 25

[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true

[[review.reviewers]]
model = "claude-haiku-4.5"
effort = "high"

[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex"

[profiles.claude-review]
kind = "claude"
home = "/home/me/.claude"

[bundles.product]
primary_repo = "product"

[[bundles.product.repositories]]
id = "product"
github = "acme/product"
destination = "product"

[machines.local.build_cache]
max_size = "100GiB"

[targets.localhost]
kind = "bare"

[targets.podman]
kind = "podman"
pull_policy = "auto"
```

## Substituições de processo e de caminho

Estas variáveis afetam o controlador em execução ou os processos que o
acompanham. Defina-as no ambiente que inicia o daemon e depois execute
`mj daemon restart`.

| Variável | Finalidade |
| --- | --- |
| `MJ_CONFIG_DIR` | Diretório que contém o `config.toml`. |
| `MJ_DATA_DIR` | Diretório que contém o armazenamento SQLite, os arquivos de recuperação, os logs, o estado do visualizador, os diagnósticos e a memória dos projetos. |
| `MJ_WORKER_BINARY` | Binário de worker exato; a substituição de worker de maior prioridade, que precisa indicar um arquivo. |
| `MJ_WORKER_DIR` | Diretório que contém workers Linux portáteis nomeados pela arquitetura. |
| `MJ_WORKER_URL` | Modelo de URL de worker alternativo; `{target}` se expande para o target triple. Exige `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Digest hexadecimal de 64 caracteres obrigatório para `MJ_WORKER_URL`. |
| `MJ_VOICE_WORKER` | Caminho do helper local de ditado. |
| `MJ_INSTANCE` | Nome da instância; mesmo efeito que `--instance`. |
| `MJ_SSH_CONTROL_MASTER` | Defina como `0` para desativar o compartilhamento de conexões SSH (ControlMaster) para diagnóstico. O Mjolnir descobre quantas sessões cada conexão compartilhada transporta pela recusa do servidor e não tem configuração para isso; consulte o [guia de SSH](/pt-br/ssh/#compartilhar-conexões-por-host). |
| `MJ_DEV_RESTART_STALE_DAEMON` | Quando definida com qualquer valor, um cliente reinicia um daemon em execução cujo executável foi substituído, ou cujos workers de desenvolvimento mudaram, desde que ele iniciou, a menos que o build do daemon seja mais novo que o do cliente. Para cópias de trabalho de desenvolvimento. |
| `MJ_TURN_STALL_TIMEOUT_MS` | Milissegundos de silêncio do harness, sem nenhuma chamada de ferramenta aberta, depois dos quais o worker encerra o turno com o motivo `harness_inactive`. Desativado, a menos que definido com um valor positivo. |
| `MJ_TURN_TOOL_STALL_TIMEOUT_MS` | Milissegundos que uma chamada de ferramenta pode durar antes que o worker encerre o turno da mesma forma. Desativado, a menos que definido com um valor positivo. |
| `MJ_GITHUB_CLI_BIN` | Caminho ou nome do comando da GitHub CLI usada para ler tokens. |
| `RUST_LOG` | Filtro de tracing/logs para os processos do Mjolnir. |
| `GH_TOKEN`, `GITHUB_TOKEN` | Origem do token do GitHub, verificada nessa ordem antes de `gh auth token`, para clones privados e para a sincronização com as sessões não locais ativas quando nenhuma substituição de token de sessão nem App está configurado. |
| `GIT_SSH_COMMAND` | Substitui o comando SSH não interativo do Mjolnir no Git que o daemon executa para alcançar um remoto: o cache de clones, as verificações de base dos pontos de controle, as verificações de árvores de trabalho gerenciadas e de publicação neste computador e a leitura da origem em um Mover. O Git executado em um destino segue as configurações SSH próprias desse destino. |

A busca do worker verifica `MJ_WORKER_BINARY`, `MJ_WORKER_DIR`, os workers
empacotados ou irmãos, o `mj-worker` nativo que acompanha um ambiente de
execução bare nesta máquina e, por fim, a alternativa de URL verificada.
O instalador de versões normal já fornece as duas arquiteturas de worker Linux
portátil compatíveis.

As variáveis de diretório home dos harness influenciam a descoberta automática
da primeira execução e o **Detectar perfis** das Configurações. Os perfis
existentes mantêm os diretórios home configurados:

| Harness | Variável de descoberta | Diretório home convencional |
| --- | --- | --- |
| Codex | `CODEX_HOME` | `~/.codex` |
| Claude Code | `CLAUDE_CONFIG_DIR` | `~/.claude` |
| Kimi Code | `KIMI_CODE_HOME` | `~/.kimi-code` |
| Grok Build | `GROK_HOME` | `~/.grok` |
| Muse Code | `XDG_CONFIG_HOME` (pai do diretório home) | `~/.config/muse` |
| OpenCode | `XDG_CONFIG_HOME` (pai do diretório home) | `~/.config/opencode` |
| DSH | `DSH_ACP_DATA_DIR` | `~/.dsh` |

O instalador de versões aceita separadamente `MJOLNIR_INSTALL_DIR` (preferido
em relação a `INSTALL_DIR`), `MJOLNIR_GITHUB_OWNER`, `MJOLNIR_VERSION`,
`GITHUB_TOKEN` e `PROFILE`. Consulte [Instalar o Mjolnir](/pt-br/install/).

## Dados que não ficam no `config.toml`

O diretório de dados da plataforma, ou `MJ_DATA_DIR`, contém o estado
operacional:

- `mj.sqlite3` para as sessões, os espaços de trabalho, os rascunhos, as
  fronteiras de leitura, as escolhas de recursos memorizadas e o histórico de
  prompts;
- `sessions/` para os arquivos de recuperação;
- `projects/<project-key>/memory/` para a memória canônica dos projetos;
- `logs/` e `daemon.log` para os logs;
- `daemon.json` para a descoberta do daemon;
- `api-token`, `phone-cookie-key` e `phone-cookie-revocations.json` para as
  credenciais da API e do visualizador e os registros de logout; e
- `diagnostics/` para os relatórios de diagnóstico.

As réplicas das sessões são sincronizadas com a memória canônica do projeto nos
pontos de controle, usando uma mesclagem de três vias linha por linha, incluindo
exclusões. Se as sessões alterarem as mesmas linhas, um modelo utilitário
disponível as mescla; caso contrário, a sessão que está sendo mesclada vence. O
Mjolnir não cria uma pasta de conflitos.

O Claude Code usa a memória de projeto nativa. Os outros harness leem e gravam
a réplica da sessão diretamente com as próprias ferramentas de arquivo; o
contexto de inicialização fornece a eles o caminho dela e descreve a convenção
do índice `MEMORY.md`.

Não edite manualmente o banco de dados nem os arquivos do daemon. Use a TUI, o
visualizador e os comandos da [referência da CLI](/pt-br/cli-reference/).
Consulte [Durabilidade e recuperação](/pt-br/durability/) antes de mover ou
excluir arquivos de sessão.

## Telemetria `[telemetry]`

```toml
[telemetry]
enabled = false
```

A coleta de relatórios de erro é desativada por padrão. As alterações entram em vigor na reinicialização do daemon. `DO_NOT_TRACK` e `CI` também podem desativar a coleta.
