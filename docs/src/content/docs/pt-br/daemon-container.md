---
title: Executar o daemon em um contêiner
description: Executar o daemon do Mjolnir como uma instância autônoma do Docker ou do Podman, com o próprio volume de dados.
sourceHash: "74097b8d8089"
---

Por padrão, o Mjolnir executa o daemon no host. Definir `[daemon] runtime` como
`docker` ou `podman` é uma opção que precisa ser ativada explicitamente e que
move o daemon inteiro para um único contêiner de longa duração.

O contêiner é uma máquina própria. Ele tem rede e namespace de PIDs privados,
o próprio sistema de arquivos e um único volume de dados nomeado montado em
`/var/lib/mjolnir`. Ele não monta o seu diretório home, as cópias de trabalho
dos projetos nem os diretórios de dados do host, a menos que você os peça em
`[daemon] mounts`. Tudo o que pertence ao Mjolnir — o banco de dados de
sessões, a configuração, os diretórios home dos harness, os caches, os pontos
de controle e o índice de histórico — fica nesse volume.

## Ativar

```toml
[daemon]
runtime = "docker"          # or "podman"; "host" is the default
# image = "ghcr.io/brokkai/mjolnir/daemon:latest" # optional override
# mounts = ["/srv/projects"]  # optional host directories
```

Depois, execute qualquer comando:

```console
mj sessions
```

A primeira inicialização baixa `ghcr.io/brokkai/mjolnir/daemon`, cria o volume
nomeado e o contêiner e inicia `mj daemon-run` dentro dele. As versões
publicadas usam a tag da própria versão, e as builds de desenvolvimento usam
`:latest`. As inicializações seguintes reutilizam o mesmo contêiner e o mesmo
volume. O `mj daemon status` informa o nome do contêiner.

Esse padrão é diferente de `ghcr.io/brokkai/mjolnir/session-base:latest`, a
imagem de sessão padrão do Mjolnir, baseada no Ubuntu 24.04, com o Node.js e os
harness de agente pré-instalados nas versões fixadas. Alterar a imagem de um
destino de sessão não altera a imagem do daemon.

A imagem traz o daemon e o worker de sessão. As sessões com destino
`localhost` executam o worker dentro do contêiner do daemon. O Mjolnir prepara
sob demanda os harness e o Node.js nas versões fixadas para as sessões, a
descoberta de modelos, o `mj login` e as verificações de cota. As instalações
dos harness e os logins persistem no volume.

A imagem é construída a partir de `containers/Containerfile.daemon`. Para
construí-la a partir de uma cópia de trabalho Git, execute
`scripts/build-daemon-image.sh podman` (ou passe `docker`) e defina
`[daemon] image` como `localhost/mjolnir/daemon:dev`.

## Dados e reinicializações

O volume é a parte durável. Parar o daemon, substituir a build dele ou
iniciá-lo novamente não perde o armazenamento nem a configuração. Remover o
contêiner enquanto o volume dele permanece também é seguro; a próxima
inicialização cria um novo contêiner e monta o mesmo volume.

O `mj daemon stop` pede ao daemon que pare. Se ele não responder, o Mjolnir
para o contêiner por meio do mecanismo de contêineres. Uma parada forçada
também para os workers em execução nesse contêiner.

## Configuração e logins

Inicie o `mj` em um volume novo e espere a caixa de diálogo de boas-vindas
terminar de descobrir os agentes. A configuração da primeira execução prepara
os harness no contêiner do daemon e configura o volume. Use `mj login` para
entrar.

```console
mj login --profile codex
```

Quando o posicionamento em contêiner está ativado, o `mj login` e as
verificações de pré-requisitos do `mj doctor` são executados dentro do
contêiner do daemon, com os diretórios home, de dados e de configuração
apontando para o volume.

## Diretórios do host

Por padrão, o contêiner não tem nenhum arquivo do host. Para permitir que uma
sessão edite um diretório no host, indique-o explicitamente:

```toml
[daemon]
runtime = "docker"
mounts = ["/srv/projects"]
```

O diretório aparece no mesmo caminho absoluto dentro do contêiner. É uma
montagem bind comum: as alterações que o agente faz são alterações no host.
Nada mais do host fica visível.

## Voltar para o host

`host` e `docker`/`podman` são posicionamentos diferentes, com diretórios de
dados diferentes. Voltar não é necessário para o uso normal. Se você voltar,
trate o volume como a fonte da verdade e copie ou exporte o que precisar antes
de iniciar um daemon no host; os dois armazenamentos não são mesclados
automaticamente.

## Requisitos

- Docker com um daemon Linux acessível, incluindo o Docker Desktop no macOS ou
  no Windows.
- Ou Podman sem root no Linux.
- O mecanismo de contêineres precisa conseguir baixar imagens de `ghcr.io`.
