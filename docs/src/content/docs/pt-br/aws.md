---
title: "Máquinas AWS EC2"
description: "Criar, listar e destruir hosts Podman persistentes do EC2 para sessões do Mjolnir com mj ec2."
sourceHash: "9a84b45d849e"
---

O Mjolnir provisiona hosts EC2 persistentes com Podman. As sessões compartilham
o host e o cache de compilação; encerrar uma sessão remove o contêiner dela. O
host continua existindo até que o `mj ec2 destroy` o encerre.

## Hosts Podman persistentes

O Mjolnir usa o AWS SDK for Go v2 para fazer solicitações diretamente à AWS e
resolve as credenciais pela cadeia padrão de credenciais da AWS. O OpenSSH é
necessário para gerenciar o host. A instalação da AWS CLI é opcional.

O SDK não usa credenciais `AssumeRole` armazenadas em cache pela AWS CLI nem
solicita MFA por meio de `mfa_serial`. Para operações sem intervenção, use um
perfil do IAM Identity Center (SSO) já autenticado ou configure
`credential_process` com um provedor não interativo que possa renovar as
credenciais.

Os hosts EC2 e snapshots existentes reutilizam o nome de perfil da AWS salvo.
Ao trocar de provedor, mantenha esse nome de perfil, a conta da AWS, a função e
a região, e confirme que o provedor fornece a identidade final sem solicitar
MFA por meio de `mfa_serial`.

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8
mj ec2 list
mj new --workspace work --profile codex --target builder --bundle project
mj ec2 destroy builder
```

As flags obrigatórias `--cpus` e `--memory-gib` definem o tamanho padrão de cada contêiner de sessão.

O `create` inicia a imagem oficial atual do Ubuntu 24.04 para a arquitetura de
CPU da instância, instala o Podman sem root e aguarda as verificações de status
do EC2 e o cloud-init. Ele adiciona a máquina SSH e o destino Podman à sua
configuração ativa e, em seguida, pré-carrega a imagem de desenvolvimento do mj
por meio do mesmo atualizador de imagens usado pelo daemon. Uma sessão iniciada
enquanto esse pré-carregamento está em andamento aguarda na barreira de imagens
compartilhada do mj em vez de iniciar outro download. Se o pré-carregamento
falhar, a criação mantém o host registrado e exibe um aviso; o daemon pode
tentar o download novamente. As sessões SSH sem isolamento ficam desativadas
para este host; o SSH continua sendo usado para gerenciar o Podman. A VM
continua em execução quando as sessões são suspensas ou destruídas. As cobranças
sob demanda de computação, armazenamento e rede continuam até que você a pare ou
a destrua.

Adicione `--spot` para solicitar um host Spot de uso único. Opcionalmente, passe
`--spot-max-price <USD/h>`; sem ele, o preço sob demanda é o limite.
As recusas por falta de capacidade avançam pelas preferências de tipo e de zona
solicitadas. Um preço máximo abaixo do preço Spot interrompe a busca, porque a
AWS mantém essa solicitação aberta e ainda pode atendê-la; execute
`mj ec2 destroy` na operação para cancelá-la. Hosts Spot não podem ser parados
nem iniciados. A AWS pode recuperá-los com um aviso de melhor esforço de
aproximadamente dois minutos. Um monitor IMDSv2 do daemon em cada host Spot Podman ativo envia o espelho do ponto de controle ao vivo e, quando ativado, `.mj/keep` ao S3. Adicione `--auto-replace` com `--spot` para provisionar uma substituição e retomar automaticamente as sessões interrompidas. O `mj ec2 destroy` também cancela uma solicitação Spot
pendente. Adicionar tags à solicitação exige as permissões RunInstances e
CreateTags do EC2 para o recurso `spot-instances-request`.

As sessões em execução publicam pontos de controle ao vivo incrementais no armazenamento local `session-mirrors/` do daemon na conexão do worker, no fim de um turno, em alterações de referência ou commit do Git, no aviso de interrupção do EC2 Spot e na suspensão explícita. O trabalho posterior ao último espelho publicado ainda pode ser perdido se o destino desaparecer.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contém arquivos temporários grandes, evidências e recibos. Ele é excluído do Git e dos espelhos de pontos de controle do daemon. Mover para outra máquina o transfere diretamente; Suspender o descarta após a confirmação de descarte do keep.

Em destinos EC2 Spot, `.mj/keep` é sincronizado com o S3 por padrão; em outros destinos EC2, ative com `keep_s3 = true` (a configuração do destino EC2; Automático a ativa no Spot) ou `mj ec2 create --keep-s3`. O bucket padrão, `mj-keep-<account-id>-<region>`, é criado quando necessário com acesso público bloqueado, criptografia AES-256 padrão, versionamento desativado e uma regra para cancelar uploads multipart incompletos após um dia. Altere-o com `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` ou `--keep-bucket off` para desativar a sincronização, inclusive no Spot.

O daemon assina previamente URLs de curta duração com suas credenciais AWS e as envia pelo relay SSH; não é necessária uma função do IAM para a instância. O worker envia os arquivos alterados diretamente ao S3 na conexão, no fim de um turno, em alterações de referência ou commit do Git e em avisos de interrupção Spot, usando uploads multipart acima de 16 MiB; o daemon conclui esses uploads e exclui as chaves removidas. Após a perda do host EC2, a substituição automática ou `mj resume` em qualquer destino baixa os arquivos salvos e verifica seu SHA-256 antes de iniciar o worker. Uma falha no download ou na verificação interrompe Retomar antes do início do worker, impedindo que um diretório vazio sobrescreva o S3. A barreira após a perda do Spot preserva o prefixo; Suspender ou Destruir intencionalmente, ou Mover para um destino sem a mesma configuração de keep no S3, exclui o prefixo da sessão e os uploads multipart incompletos.

O create também eleva os limites do kernel do host para muitos contêineres ao
mesmo tempo (`/etc/sysctl.d/90-mj-limits.conf`: instâncias e observações do
inotify, cota do keyring); `mj ec2 tune <name>` reaplica esse arquivo a um host
existente.

O tipo de instância é obrigatório. `--zone` é obrigatório e fornece a região;
`--region` pode substituir a região inferida. `--aws-profile` seleciona as
credenciais da AWS, independentemente dos perfis de harness do mj. A sub-rede
padrão precisa ter um gateway da internet; use `--subnet` para outra sub-rede
pública nessa zona. O comando cria um Elastic IP com tags (estável entre
paradas e inicializações), uma chave SSH dedicada e um grupo de segurança que
permite SSH somente a partir do IPv4 público descoberto do controlador ou do
`--ssh-cidr` explícito. Ele exige IMDSv2 e anexa um disco raiz gp3 criptografado
de 16 GiB para o sistema operacional, além de um disco de dados gp3
criptografado de 200 GiB formatado como XFS (`reflink=1`, montado em
`/mnt/ebs`). `--disk-gib` define o tamanho do disco de dados, `--disk-mbps`
define a taxa de transferência dele em MiB/s e `--disk-iops` define as IOPS
provisionadas.
As opções de desempenho omitidas usam os padrões gp3 da AWS (125 MiB/s e 3.000
IOPS). A AWS valida a combinação de tamanho e desempenho solicitada em relação
aos seus [limites do gp3](https://docs.aws.amazon.com/ebs/latest/userguide/general-purpose.html).
Por exemplo:

```console
mj ec2 create <instance-type> --zone us-east-1a --name builder --cpus 4 --memory-gib 8 \
  --disk-gib 512 --disk-mbps 500 --disk-iops 12000
```

`/tmp` e `/home/ubuntu` são montados via bind em `/mnt/ebs` pelo UUID do
sistema de arquivos, mantendo os caches de repositório, os uploads preparados e
os arquivos temporários fora do disco do sistema operacional. Todo host Podman
recebe o `mbx` do mj na versão fixada, sem seleção de linker, porque os
contêineres leem a configuração do mbx do host como está (consulte
[Cache de compilação](/pt-br/containers/#cache-de-compilação-mbx)). Sem SSDs
NVMe locais, o Podman usa o OverlayFS nativo sem root em
`/home/ubuntu/.local/share/containers/storage`, e o `mbx` usa `/mnt/ebs/mbx` no
volume EBS XFS.

Instâncias com SSDs NVMe locais, como C8id ou M8id, usam automaticamente esses
SSDs em um pool ZFS distribuído (striped). Somente os dispositivos identificados
como armazenamento de instância do EC2 entram no pool; o EBS continua sendo o
disco do sistema operacional e do diretório home. `--zfs-cache`, além disso,
recusa um tipo de instância sem armazenamento NVMe local adequado.

O pool é montado em `/mnt/nvme` com compressão lz4, registros de 128 KiB,
`xattr=sa` e tempos de acesso relativos. As camadas graváveis e os volumes
nomeados do Podman ficam em `/mnt/nvme/podman`, usando o OverlayFS sem root por
meio do `fuse-overlayfs`. Cada contêiner do mj tem o próprio volume Podman
montado em `/tmp`, de modo que tanto a camada do espaço de trabalho quanto os
arquivos temporários dele usam NVMe. Em hosts com NVMe local, o `mbx` fica em
`/mnt/nvme/mbx`.

O conteúdo dos SSDs locais sobrevive a uma reinicialização, mas é perdido ao
parar e iniciar a instância, na hibernação ou no encerramento, incluindo todos
os espaços de trabalho dos contêineres e os volumes `/tmp`. Suspenda as sessões
em pontos de controle verificados antes de parar o host quando o trabalho delas
precisar sobreviver. Um serviço de inicialização importa o pool existente ou
recria um armazenamento vazio após a perda do armazenamento de instância. Os
serviços de usuário sem root aguardam por ele; discos com assinaturas não
relacionadas nunca são formatados.

O `list` mostra os hosts com tags e as criações locais não concluídas. Sem
`--region`, ele consulta as regiões presentes nos seus registros de
provisionamento salvos para o perfil da AWS selecionado ou, quando não há
registros, a região padrão configurada no SDK. Passe `--region` para descobrir
hosts criados a partir de outro controlador. Adicione `--json` para obter uma
saída legível por máquina em `create` e `list`.

Toda criação exibe um ID de operação e um comando de limpeza antes de alocar
recursos na nuvem. Se a inicialização do sistema, o registro do destino ou uma
solicitação à nuvem falhar, os recursos próprios e a chave SSH continuam
disponíveis para inspeção. Use `list` e depois `destroy <operation-id>` para
limpar antes de tentar novamente. Uma resposta de inicialização perdida pode ser
recuperada por meio das tags da AWS da mesma operação; não tente novamente, de
forma manual, uma inicialização incerta com um novo client token. Uma
inicialização incerta continua no `list` com o client token dela e as buscas de
descoberta. Cada nova tentativa de `destroy` busca novamente pelo client token
da instância e pelas tags da operação (e pelas tags da solicitação Spot, no caso
de uma inicialização Spot). Se a AWS ainda não retornar nenhuma instância, o
registro e as chaves são mantidos. O inventário de instâncias do EC2 tem
consistência eventual, por isso o `destroy` também mantém o registro quando não
consegue ver um ID de instância que o `RunInstances` confirmou; tente novamente
depois que a AWS se atualizar. Quando o encerramento é confirmado, o registro
guarda esse fato para que uma nova tentativa possa concluir uma limpeza parcial
depois que o EC2 deixar de listar a VM encerrada. Depois de verificar o console
da AWS você mesmo, `mj ec2 destroy <operation-id>
--forget-uncertain` exclui apenas o registro local da operação e as chaves dele;
ele não exclui recursos da AWS nem remove a configuração. Ele também aceita um
registro cuja instância confirmada o EC2 não listou. Nesse caso, ele primeiro
verifica novamente a conta, a região e o ID de instância registrados e recusa a
operação enquanto o EC2 listar a instância, mas um inventário ainda atrasado não
consegue provar que uma instância deixou de existir: use isso somente depois de
confirmar no console da AWS que nenhuma instância está em execução.

O `destroy` aceita um nome de destino, um ID de instância ou um ID de operação.
Ele encerra permanentemente a VM gerenciada selecionada, incluindo todas as
sessões e os discos EBS dela, depois libera o Elastic IP com tags dela e remove
somente o grupo de segurança e o par de chaves com tags dela, a configuração do mj
correspondente e os arquivos de chave locais. Ele preserva as credenciais e a
configuração até que o encerramento na nuvem seja bem-sucedido e pode ser
repetido após uma limpeza parcial. Ele não encerra VMs sem a tag de propriedade
`mj:managed-by=mj-ec2`. Os registros de sessão em um host destruído mantêm a
transcrição, mas não conseguem mais alcançar esse host; suspenda ou destrua as
sessões antes quando quiser preservar os dados de recuperação delas ou a
limpeza normal das sessões.

As permissões da AWS incluem a descoberta de instâncias, imagens, sub-redes e
tipos do EC2, a criação e exclusão de pares de chaves e grupos de segurança com
tags, a autorização de entrada, a inicialização, as verificações de status, o
encerramento, a alocação, associação e liberação de Elastic IPs e o
`GetParameter` do SSM para a imagem pública do Ubuntu.
Nenhuma função do IAM nem VPC é criada.
