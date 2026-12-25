---
title: Solução de problemas
description: Diagnosticar a configuração inicial, a autenticação, o PATH, as teclas do terminal, os destinos, o acesso web, os pontos de controle e a recuperação do Mjolnir.
sourceHash: "67a74cc3b6bb"
---

Comece pelo diagnóstico do próprio Mjolnir. As verificações dele usam o mesmo
código de validação de configuração e de destinos usado na configuração
inicial e na inicialização das sessões, portanto as correções que ele sugere
são mais úteis do que uma lista genérica de pacotes.

## O ciclo que começa pelo doctor

Execute o relatório legível por máquina:

```console
mj doctor --json
```

Depois:

1. Siga todas as verificações cujo status é `fixable`.
2. Execute `mj doctor --json` novamente.
3. Repita até que nenhuma verificação esteja como `fixable`.
4. Se você usa contêineres, termine com um teste de ponta a ponta de um
   destino descartável:

   ```console
   mj doctor --json --smoke
   ```

`--smoke` vai além das verificações estáticas de pré-requisitos do Podman, do
Docker e do Apple container, nesta máquina ou via SSH: ele inicia um contêiner
descartável, executa algo dentro dele e o remove. Ele não executa teste de
fumaça de um ambiente de execução bare em nenhuma máquina. O teste do Docker
também comprova o caminho de anexo de diretório gravável com OverlayFS e a limpeza.

Para passar o problema a outro agente de código com tudo o que ele precisa,
gere as instruções da plataforma e inclua o relatório JSON mais recente:

```console
mj doctor instructions --platform linux
# or
mj doctor instructions --platform macos
```

A saída legível por pessoas do `mj doctor` é prática em um terminal; o JSON é
melhor para os IDs exatos das verificações, para automação e para relatos de
problemas. Um aviso ainda pode ser importante, mas somente `fixable` significa
que o ciclo do doctor não convergiu.

O `mj doctor` informa um problema quando o Git no controlador ou em um destino
bare SSH configurado é anterior à versão 2.39.5. Atualize o Git na máquina
indicada. A revisão antes do push não consegue revisar trabalho mesclado com
uma versão mais antiga.

## A configuração está ausente, é inválida ou vem de uma build mais recente

Se `config.toml` não existir, execute `mj` e abra **prefix+s Configurações**
para adicionar ou detectar um perfil de agente. As opções de destino local são
fornecidas automaticamente. As sessões em contêineres gerenciados também
precisam de um bundle; uma sessão bare, em vez disso, seleciona um diretório
existente. Somente um diretório bare SSH precisa ser um projeto Git com
commits.

Para um erro de TOML, corrija exatamente o caminho e o tipo indicados pelo
`mj doctor`. O esquema do Mjolnir rejeita campos desconhecidos em vez de
ignorar silenciosamente um erro de digitação. Consulte a [Referência de
configuração](/pt-br/configuration/) para ver todos os campos.

Um Mjolnir mais antigo se recusa a carregar uma configuração gravada por último
por uma build mais recente. Atualize o Mjolnir ou use a build mais recente; não
diminua o valor de `version` manualmente.

## Um clone bare não contém minhas alterações locais

Quando **Criar uma cópia de trabalho isolada** está marcada para uma nova sessão
bare, o Mjolnir cria um clone independente. As alterações da origem não entram
nesse clone. Se você esperava ver arquivos sem commit do diretório
selecionado, inspecione-os lá, na cópia de trabalho selecionada no destino
local ou remoto:

```console
git -C <project-directory> status --short --untracked-files=all
```

Para um clone baseado em rede, faça commit e push do trabalho e selecione a
branch que o contém; o padrão é a branch padrão do remoto. Para trabalhar
diretamente no diretório selecionado, com as alterações atuais dele, desmarque
**Criar uma cópia de trabalho isolada** na revisão final. Consulte
[Destinos](/pt-br/targets/#ambientes-de-execução-bare) e [Espaços de trabalho e
bundles](/pt-br/workspaces-bundles/).

## Um perfil de harness não está autenticado

Execute o login pelo Mjolnir, para que ele use o diretório home configurado do
perfil:

```console
mj login --profile <profile-id>
```

Se existir exatamente um perfil, `--profile` é opcional, mas indicá-lo elimina
a ambiguidade. Depois, execute `mj doctor --json` novamente. Se o doctor ainda
informar que não há autenticação utilizável:

- confirme que `[profiles.<id>].home` aponta para o diretório home usado por
  essa conta do harness;
- verifique se o login do harness foi concluído e gravou o marcador de
  autenticação normal dele dentro desse diretório home;
- verifique se o tipo do perfil corresponde aos arquivos do diretório home; e
- resolva qualquer falha de executável ou de `PATH` antes de repetir o login.

Um perfil DSH não tem login, e o `mj login` o recusa. Ele se autentica com
`DEEPSEEK_API_KEY`: a chave salva no próprio `.credentials.yaml` do DSH,
depois o ambiente com que o Mjolnir foi iniciado, depois o `.env` no diretório
home do DSH e, por fim, o `environment` do perfil; o `mj doctor` e a sessão
recusada dizem como fornecê-la. Exporte a chave antes de executar `mj`, ou
execute `mj daemon restart` depois de exportá-la em um novo shell.

Para sessões do Claude Code sem supervisão ou simultâneas, prefira um setup
token de longa duração:

```console
mj login --profile <claude-profile-id> --setup-token
```

Ele evita que cópias de sessão concorrentes tentem renovar a mesma concessão de
atualização OAuth de uso único. O comportamento das credenciais e os limites
dele são explicados em [Limites de segurança](/pt-br/security/); os campos dos
perfis estão em [Perfis e harness](/pt-br/profiles/).

### A autenticação do GitHub falha dentro de um destino

Verifique primeiro o controlador:

```console
gh auth status
```

O Mjolnir sincroniza o token ativo do `gh` com as sessões ativas não locais.
Ele não copia chaves SSH, e as sessões locais sem isolamento ficam de fora
dessa sincronização de token. Autentique o `gh` no controlador, espere a
próxima sincronização e use URLs Git HTTPS em destinos isolados.

Para um repositório configurado com `local`, as sessões isoladas resolvem os
remotos de rede padrão de fetch e de push dele. Verifique esses URLs e a branch
padrão anunciada pelo remoto de fetch. Os commits locais não publicados e os
arquivos modificados não são copiados, portanto limpar a árvore de trabalho do
host não corrige uma falha de autenticação no remoto. Os repositórios sem
remotos de rede exigem uma sessão local sem isolamento. Os pontos de controle
legados com ponte para o host não podem ser retomados; inicie uma nova sessão
baseada em rede. Consulte [Espaços de trabalho e
bundles](/pt-br/workspaces-bundles/).

## O harness existe em um shell, mas o Mjolnir não consegue iniciá-lo

O Mjolnir inicia o shell da conta uma vez por worker para descobrir o ambiente
que uma sessão deve ter, e o inicia como um terminal faz: como um shell de
login interativo. Os arquivos de inicialização que um terminal lê —
`~/.zprofile` e `~/.zshrc` para zsh; `~/.bash_profile` e `~/.bashrc` para bash;
ou `~/.tcshrc`/`~/.cshrc` e `~/.login` para tcsh/csh — também são lidos,
portanto uma ferramenta que um gerenciador de versões como nvm, pyenv, asdf ou
mise coloca no `PATH` fica visível para as sessões.

Duas coisas ainda diferem do seu terminal. Um alias ou uma função do shell não
faz parte do ambiente, portanto uma ferramenta que existe apenas como alias ou
função não pode ser iniciada por uma sessão. E um worker mantém o ambiente que
descobriu quando foi iniciado, portanto, depois de alterar um arquivo de
inicialização, pare e retome a sessão em vez de esperar que um worker em
execução o leia de novo.

O `mj doctor` informa qual shell as sessões iniciam, quanto tempo essa
inicialização levou e quais `node`, `npm` e `npx` uma sessão vai encontrar.
Use-o quando uma ferramenta funciona no seu terminal, mas uma sessão não
consegue iniciá-la.

Uma configuração explícita do perfil prevalece sobre a descoberta:

```toml
[profiles.my-profile.environment]
PATH = "/opt/my-tools/bin:/usr/local/bin:/usr/bin:/bin"
```

Depois de alterar o ambiente de um perfil, reinicie o worker ou pare e retome a
sessão; um worker já em execução não relê continuamente os arquivos de
inicialização do shell. As sessões bare nesta máquina e via SSH não iniciam um
harness do ambiente a partir desse caminho: elas usam exatamente a versão
gerenciada pelo Mjolnir, e os harness baseados em Node reutilizam um Node.js
compatível do host. O DSH gerencia o `@brokkai/dsh-acp@0.8.4` no cache de
harness dele e precisa do Node.js 24.9 ou mais recente; o Mjolnir fornece um
Node.js 24.24.0 gerenciado quando necessário. Um `dsh-acp` compatível que já
esteja no `PATH` pode ser reutilizado. Kimi, Grok, Muse e OpenCode também
baixam e verificam os artefatos nas versões fixadas sem exigir `curl`, `tar`
nem um instalador de shell do fornecedor. O Mjolnir nunca invoca sudo para
configurar os harness.

As imagens de contêiner precisam expor as ferramentas necessárias no `PATH`
comum da imagem. Os comandos de shell `!` pedidos pelo agente usam `bash -lc`,
portanto o ambiente deles pode ser diferente do ambiente do worker e da ponte.
Essa diferença explica o caso comum em que `!which tool` funciona, mas a
inicialização da sessão diz que a ferramenta está ausente. Consulte [Imagens de
contêiner personalizadas](/pt-br/custom-images/) e os campos de perfil na
[Referência de configuração](/pt-br/configuration/).

## A tecla de prefixo não faz nada

Os comandos globais do Mjolnir são executados a partir de uma tecla de prefixo
no estilo do tmux (`ctrl+b` por padrão): pressione-a, solte-a e depois
pressione a letra do comando. Se pressioná-la não fizer nada, algo entre o seu
teclado e o Mjolnir está interceptando a tecla:

- **tmux ou GNU screen**, executados com o próprio prefixo padrão (`ctrl+b` no
  tmux, `ctrl+a` no screen), consomem a tecla antes que o Mjolnir a veja.
  Pressione-a duas vezes para enviar a tecla literal, da mesma forma que você
  acessaria o atalho próprio de qualquer outro aplicativo nessa tecla de dentro
  do multiplexador; ou defina outro `prefix` em `[keys]` para que as duas
  ferramentas parem de entrar em conflito.
- Um emulador de terminal ou um ambiente de desktop também pode associar a
  mesma tecla globalmente; verifique as configurações de atalhos de teclado
  dele se a explicação sobre o multiplexador não se aplicar.

Um `?` simples continua abrindo a ajuda quando o foco está fora do Prompt,
independentemente do prefixo. Consulte [Interface do
terminal](/pt-br/terminal-surface/#tecla-de-prefixo) para a tabela padrão completa e
a [Referência de configuração](/pt-br/configuration/#teclas-keys) para associar o
prefixo a outra tecla.

## Uma edição em `[keys]` não teve efeito

Uma entrada inválida em `[keys]` é um erro de configuração como qualquer outro
e indica exatamente o campo. Na inicialização, isso é fatal: o Mjolnir se
recusa a ser executado até que o arquivo seja corrigido. Enquanto o Mjolnir já
está em execução, o daemon recarrega o `config.toml` continuamente, mas mantém
a última configuração válida e apenas registra um aviso no log quando um
recarregamento falha, portanto uma edição com erro pode parecer que não fez
nada, em vez de parecer um erro. Execute `mj doctor` para ver o erro de
validação atual ou reinicie o Mjolnir para que ele seja informado na
inicialização.

## Um destino de contêiner não inicia

Execute o teste de fumaça antes de alterar a configuração do Mjolnir:

```console
mj doctor --json --smoke
```

Depois, siga o resultado específico do destino:

- **Podman:** ele precisa ser executado sem root e ter um mapeamento válido de
  UIDs/GIDs subordinados. Execute `podman info --format json` com o mesmo
  usuário que executa o Mjolnir e verifique se `host.security.rootless` é true
  e se `host.idMappings.uidmap` cobre os IDs 0 e 1 do contêiner; depois, siga
  [Podman para o Mjolnir](/pt-br/podman/). Para sessões em contêiner no macOS,
  use o Docker ou o Apple container.
- **Docker:** a CLI precisa alcançar um daemon Linux. Os diretórios anexados com cópia
  na gravação precisam de suporte funcional a OverlayFS no host do sistema de arquivos do
  daemon. Execute `docker info` e siga [Docker para o Mjolnir](/pt-br/docker/).
- **Apple container:** o controlador precisa ser um Apple silicon com macOS 26
  ou mais recente. O Mjolnir inicia automaticamente um serviço parado ao
  iniciar uma sessão e instala o kernel padrão se necessário. Consulte
  [Apple container](/pt-br/apple-container/).
- **Apple container via SSH:** execute
  `ssh <destination> /usr/local/bin/container --version` e
  `ssh <destination> /usr/local/bin/container system status --format json`
  com o usuário configurado. Instale o pacote assinado em um Apple silicon com
  macOS 26 ou mais recente. O Mjolnir inicia um serviço parado na
  inicialização. O Mjolnir encontra o `container` pelo `PATH` do sistema do
  Mac, portanto nenhuma configuração de shell é necessária. Consulte
  [Apple container](/pt-br/apple-container/).
- **SSH Podman:** execute as verificações de pré-requisitos do Podman e de
  imagem no host remoto com o mesmo usuário selecionado pelo SSH. Consulte
  [SSH e SSH Podman](/pt-br/ssh/).
- **EC2:** verifique o host com `mj ec2 list --region <region>` e depois
  verifique a conexão SSH e o ambiente de execução Podman dele. Consulte
  [AWS EC2](/pt-br/aws/).

Se o ambiente de execução funciona, mas a ponte do harness não, provavelmente
falta à imagem um binário necessário, a versão do Node, diretórios do Mjolnir
graváveis ou um `PATH` de processo comum. Compare-a com o contrato em [Imagens
de contêiner personalizadas](/pt-br/custom-images/).

### Um diretório anexado ficou somente leitura

Isso é esperado quando o Mjolnir detecta um sistema de arquivos que não pode
hospedar com segurança a sobreposição de cópia na gravação dele, incluindo NFS, SMB,
FUSE, sistemas de arquivos da família FAT e um OverlayFS já em camadas. O aviso
de inicialização indica o sistema de arquivos detectado.

Mova a origem para um sistema de arquivos Linux local compatível se precisar de
escrita, ou mantenha-a somente leitura e grave os resultados no espaço de
trabalho da sessão. Um diretório anexado gravável com cópia na gravação nunca grava de volta na
origem original. Consulte [Destinos de contêiner](/pt-br/containers/).

## O visualizador web está indisponível

Comece com:

```console
mj daemon status
```

O status inclui a versão e o PID do daemon, o estado do visualizador, o URL, o
código de login e o motivo de qualquer recuo para loopback. Depois, verifique
estes casos:

- Se o visualizador estiver desativado, defina `phone.enabled = true` e execute
  `mj daemon restart`.
- Sem TLS confiável, o visualizador intencionalmente serve apenas em
  `http://127.0.0.1:3765` por padrão. Ele não pode ser acessado de outro
  dispositivo.
- O acesso automático pela tailnet exige o MagicDNS e os certificados HTTPS do
  Tailscale. Ative-os e depois execute `mj daemon restart`. A emissão do
  primeiro certificado pode levar cerca de 30 segundos.
- O TLS explícito exige `phone.tls_cert` e `phone.tls_key`. O Mjolnir recusa um
  bind em texto simples fora do loopback e um par de chaves configurado pela
  metade.
- Cinco códigos de seis dígitos incorretos provocam um bloqueio de 30 segundos;
  bloqueios repetidos aumentam até uma hora. Espere o fim do bloqueio informado
  em vez de tentar novamente sem parar.

Consulte [Interface web](/pt-br/web-viewer/) para a configuração, [Limites de
segurança](/pt-br/security/) para o modelo de autenticação dele e a
[Referência de configuração](/pt-br/configuration/) para `[phone]`.

## Exportações de bundle ou upgrades continuam esperando

As exportações de bundle ao vivo e a substituição de workers exigem um limite
de inatividade. Uma sessão não está inativa enquanto restar qualquer um destes:

- um prompt de usuário ativo ou um turno autônomo do harness;
- um prompt ou uma alteração de configuração na fila;
- um comando de shell do usuário;
- um terminal ou um comando em segundo plano pertencente ao agente; ou
- uma barreira de ponto de controle já em andamento.

Inspecione a sessão selecionada e a fila dela. Cancele apenas o trabalho que
você aceita interromper; um comando em segundo plano pode ser trabalho real do
agente mesmo depois da última resposta visível. Quando todo o trabalho
terminar, os upgrades de worker observam o estado ocioso automaticamente;
tente novamente uma exportação de bundle adiada. Leia [Durabilidade e
recuperação](/pt-br/durability/) para conhecer as garantias exatas.

## A suspensão falhou ou uma sessão precisa de recuperação

Uma suspensão normal não destrói um destino a menos que o arquivo de
recuperação dele passe pelas verificações de soma de verificação e de
fronteira. Uma falha de suspensão, portanto, normalmente não é destrutiva: leia
o erro exato de ponto de controle ou de destino, corrija o problema de
armazenamento ou de conexão e depois escolha **Tentar suspender novamente** na
caixa de diálogo de falha, ou execute **Suspender a sessão…** novamente a
partir da paleta de comandos. Se um novo ponto de controle continuar impossível,
mas existir um arquivo verificado mais antigo, a caixa de diálogo de falha
também oferece **Descartar as alterações desde o ponto de controle…**. Isso
remove o destino ativo sem um novo arquivo e pode perder todas as alterações
feitas depois do ponto de controle mais antigo, mas deixa a sessão retomável.
**Destruir a sessão…** é diferente: remove o destino, o arquivo e o registro
permanentemente.

Se um destino gerenciado ainda estiver em execução, mas tiver desaparecido do
estado do controlador, faça uma varredura sem alterá-lo:

```console
mj recover scan --json
```

Adote exatamente o recurso que você reconhece:

```console
mj recover adopt --session <session-id> --target <target-id>
```

Os recursos criados antes dos marcadores de posse atuais também podem precisar
de `--profile` e `--bundle`. A adoção se reconecta ao worker existente e ao
diário mais recente dele no destino; retomar apenas a partir de um arquivo pode
levar a um estado mais antigo.

Uma sessão pode ter mais de um contêiner em um destino, por exemplo quando uma movimentação foi interrompida. Nesse caso, o `scan` lista cada contêiner com o nome na última coluna. O `adopt` não escolhe entre eles: lista os nomes e não altera nada. Execute o comando novamente com o que você quer:

```console
mj recover adopt --session <session-id> --target <target-id> --resource <name>
```

Destrua um recurso não rastreado somente depois de confirmar que ele é o
recurso certo e que nenhum trabalho mais recente precisa de recuperação:

```console
mj recover destroy \
  --session <session-id> \
  --target <target-id> \
  --resource <name> \
  --confirm <session-id>
```

O valor de confirmação precisa repetir o ID completo da sessão. `--resource` recebe o nome do contêiner ou o ID da instância EC2 da última coluna do `scan`, e somente um worker em um destino SSH bare, sem contêiner nem instância EC2, é destruído sem essa flag. Sem `--resource`, o `destroy` não altera nada e mostra o comando completo para cada contêiner ou instância que poderia remover. Para sessões
paradas, perdidas ou que podem ser tentadas novamente e que já aparecem no
dashboard, use as ações de retomada e de recuperação descritas em [Ciclo de
vida das sessões](/pt-br/sessions/).

## O histórico nativo está ausente, mas a cópia de trabalho sobreviveu

Quando o histórico nativo do provedor de uma sessão é perdido (por exemplo,
depois da perda da camada gravável de um contêiner ou da exclusão do diretório
home de um harness) e não existe nenhum ponto de controle de recuperação
correspondente, o Mjolnir se recusa a iniciar uma conversa em branco com o ID
de sessão antigo. Ele deixa a sessão em `Error`, mantém a cópia de trabalho
sobrevivente e mantém a transcrição canônica do Mjolnir. Tentar `mj resume`
novamente não recria o histórico nativo ausente.

Mantenha intacta a sessão com falha até que o trabalho seja resgatado. Não
execute `mj destroy` primeiro.

Leia a transcrição sobrevivente no armazenamento do controlador:

```console
mj transcript --session <old-id>
```

Uma sessão substituta também pode ler a conversa anterior com a ferramenta
`read_session` do `mj-memory`.

Encontre o ID da sessão com `mj history sessions`. Veja as chamadas que falharam com `mj history actions --session <old-id> --failed`.

Inspecione as alterações com `mj diff --session <old-id>`.

Quando a configuração Git da sessão sobreviveu, faça push de uma branch de
recuperação e inicie uma nova sessão nela:

```console
mj export --session <old-id> --kind branch --branch recovery/<old-id>
mj new --workspace <workspace> --bundle <bundle> --branch recovery/<old-id> "Continue from session <old-id>..."
```

Quando o trabalho está sem commit, você não tem acesso de push ou a raiz do
worker foi apagada (por exemplo, a camada gravável do contêiner foi perdida),
exporte um patch, ou um bundle Git para o histórico com commits, e busque
quaisquer arquivos não rastreados. Leve-os para uma nova sessão:

```console
mj export --session <old-id> --kind patch --out recovery.patch
mj fetch --session <old-id> --path <untracked-path>
mj new --workspace <workspace> --bundle <bundle>
mj put-file --session <new-id> --path recovery.patch recovery.patch
```

Aplique `recovery.patch` dentro da nova sessão. Em um destino bare, inicie uma
nova sessão diretamente no diretório sobrevivente com
`mj new --workspace <workspace> --project-directory <path>`.

`mj diff`, `mj export --kind patch`, `mj export --kind bundle` e `mj fetch`
preparam o worker de controle automaticamente quando o binário do worker
antigo foi apagado junto com a camada do contêiner. `mj export --kind branch`
exige que a configuração Git da sessão ainda esteja presente no destino.

Depois de verificar a substituta, remova a sessão com falha:

```console
mj destroy --session <old-id>
```

A destruição indexa a conversa no índice de histórico antes de remover os
recursos da sessão com falha. Consulte [O que sobrevive a uma
falha](/pt-br/durability/#o-que-sobrevive-a-uma-falha) para as garantias
relacionadas.

## Notificações e Web Push

Verifique a permissão de notificações do sistema operacional e a permissão de
notificações do navegador para o site. O Web Push exige um contexto seguro: use
HTTPS, ou HTTP em loopback na máquina local. No iOS, adicione a interface web à
Tela de Início e abra-a por lá. Verifique o status de push do dispositivo e
teste a entrega na interface web; consulte
[Notificações](/pt-br/notifications/).

## Ditado por voz

Se o ditado estiver indisponível, instale o `mj-voice-worker` ao lado do `mj`
ou defina `MJ_VOICE_WORKER` com o caminho do executável dele. Permita o acesso
ao microfone e verifique o dispositivo de entrada selecionado; o WSL pode
precisar de um servidor Pulse do WSLg acessível. Para falhas de transcrição,
verifique o erro informado, que diz com o que o daemon fez a transcrição. Sem
um perfil do Codex conectado com o ChatGPT ou com uma chave de API da OpenAI, o
próprio mecanismo de fala do daemon faz a transcrição, e o primeiro ditado
espera enquanto cerca de 250 MB são baixados do GitHub: um download com falha
é informado, e o ditado seguinte tenta novamente. Esse mecanismo precisa da
biblioteca padrão C++ (`libstdc++`) em um host de daemon Linux. Consulte
[Ditado por voz](/pt-br/terminal-surface/#ditado-por-voz).

## Qual build está em execução

O cliente em que você digita os comandos e o daemon com que ele conversa são
programas separados e podem ser de versões diferentes, portanto um relato de
bug deve indicar os dois.

- **O cliente:** `mj --version` exibe a versão, por exemplo `mj 3.2.0`.
- **O daemon:** `mj daemon status` exibe a build do daemon na primeira linha,
  por exemplo `(version 3.2.0+3c17f6cd, committed ..., built ...)`. A linha
  seguinte diz `This daemon runs this build.` quando o cliente é essa mesma
  build; caso contrário, descreve a build do cliente ao lado da do daemon.
- **No dashboard:** o painel Espaços de trabalho mostra as duas. A borda
  superior dele indica o cliente (`MJOLNIR v3.2.0`), e a borda inferior indica
  o daemon ao qual o dashboard está conectado (`daemon 3.2.0+3c17f6cd`). O
  dashboard consulta o daemon a cada dois segundos, portanto a borda inferior
  acompanha um daemon que é substituído enquanto o dashboard continua aberto e
  fica vazia enquanto nenhum responde. Uma barra lateral estreita a encurta
  para `daemon 3.2.0`.
- **No visualizador web e no cliente desktop:** os dois são servidos pelo
  daemon, portanto a versão que mostram (`Mjolnir v3.2.0`) é a do daemon.

As versões até a 3.1.0 eram compiladas a partir do código-fonte original em
Rust do Mjolnir; consulte [Migrar de uma versão em
Rust](/pt-br/install/#migrar-de-uma-versão-em-rust).

## Coletar diagnósticos úteis

Quando as correções integradas não forem suficientes, colete:

- `mj --version` e a primeira linha de `mj daemon status`, o sistema
  operacional, a arquitetura, o ID do perfil de harness e o ID do destino
  (consulte [Qual build está em execução](#qual-build-está-em-execução));
- a saída mais recente de `mj doctor --json`;
- o erro exato de inicialização, de ponto de controle, de retomada ou do
  visualizador; e
- o `mj-daemon-*.log` mais recente no subdiretório `logs/` do diretório de
  dados da plataforma do Mjolnir, que é o log próprio do daemon de longa
  duração; os arquivos `mj-tui-*.log` e `mj-cli-*.log` desse diretório são de
  execuções mais curtas do dashboard e de comandos avulsos, mantidos
  separadamente.

Defina `MJ_DATA_DIR` somente quando quiser substituir intencionalmente esse
diretório de dados da plataforma. As falhas de conexão com o worker incluem o
registro de saída do worker e o final de `worker.log` quando o Mjolnir ainda
consegue alcançar o destino, portanto preserve a cadeia de erros completa. No
Linux e no macOS, um novo início do worker mantém o log da execução anterior como
`worker.previous.log`, ao lado do `worker.log` atual; no Windows, cada início
grava o próprio `worker-launch-<id>.log`.

Não anexe a um relato arquivos brutos de autenticação dos harness, tokens do
GitHub, chaves privadas TLS, arquivos de recuperação nem um diretório home de
perfil inteiro. Caminhos e impressões digitais de credenciais não secretas
ainda podem identificar você; revise a saída de diagnóstico antes de
compartilhá-la.
