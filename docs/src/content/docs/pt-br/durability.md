---
title: Durabilidade e recuperação
description: Entender como diários, pontos de controle, parada e retomada, sobrevivência dos workers, adoção de órfãos e upgrades protegem uma sessão do Mjolnir.
sourceHash: "d65abb98e10d"
---

O Mjolnir separa a sessão lógica do destino que a executa no momento. O worker
do lado do destino torna durável a atividade atual; um arquivo de recuperação
verificado permite que o controlador recrie a sessão depois que esse destino é
parado ou perdido.

Essas camadas são complementares. Um worker ativo tem o diário e a fila mais
recentes. Um arquivo de recuperação é o ponto mais recente, guardado pelo
controlador, a partir do qual um novo destino pode ser construído. O trabalho
mais recente do que esse arquivo só pode ser recuperado enquanto o destino original
e o armazenamento do worker dele ainda existirem.

## O diário do lado do destino

Cada worker de sessão é dono de um diário de eventos ordenado, apenas de
acréscimo, e de um snapshot operacional compacto no destino dele. Os comandos e
as observações se tornam duráveis ali antes que o worker os confirme. Isso inclui
os prompts na fila, de modo que um prompt aceito atrás de um turno ativo não
depende de uma conexão aberta de terminal ou web.

Os registros do diário trazem um número ordinal e um digest do conteúdo. Na
inicialização, o worker carrega o snapshot durável dele, valida e reproduz apenas
a cauda limitada de falha que vem depois dele e serve o histórico mais antigo a
partir dos segmentos do diário quando o controlador pede. Os registros atuais do
Mjolnir 2 são autodescritivos: o digest de cada registro verifica esse registro,
enquanto fronteiras ordenadas comprovam qual prefixo exato um controlador ou um
ponto de controle aceitou. Os registros encadeados legados continuam legíveis,
mas a documentação nova não deve tratar o diário atual como uma única cadeia de
hashes.

O controlador materializa os eventos do diário no banco de dados local de
sessões e confirma uma fronteira verificada. Os workers atuais podem então
descartar o histórico do diário até essa confirmação. Os recibos de nova
tentativa de movimentação e as evidências de uso de sessões nativas têm a própria
retenção durável e não exigem manter o diário inteiro. Os workers mais antigos
mantêm a política de retenção condicionada aos pontos de controle até passarem
por upgrade.

## O trabalho na fila continua em ordem

O worker promove os prompts na fila um de cada vez, na ordem em que foram
aceitos. Fechar a TUI com `prefix+q`, fechar uma aba do navegador ou parar o
daemon controlador não transforma esses prompts aceitos de volta em rascunhos do
lado do cliente.

A fila espera atrás de um prompt ativo, de uma alteração de configuração, de uma
barreira de ponto de controle ou de uma operação de encerramento. O trabalho
iniciado pelo agente e os comandos em segundo plano também contam como trabalho
ativo; o Mjolnir não declara uma sessão inativa só porque o último prompt do
usuário parece concluído.

## Objetivos do Codex entre reinicializações

Um `/goal` ativo mantém a sessão ocupada entre os turnos nativos, mesmo depois
que o prompt inicial termina. Os upgrades automáticos de worker e as exportações
de bundle ao vivo esperam até que o objetivo seja pausado ou termine. Os workers
mais antigos que não conseguem informar o estado do objetivo não são
substituídos automaticamente.

Depois de uma reinicialização de recuperação inevitável, o Mjolnir observa
qualquer continuação nativa e retoma um objetivo ativo em repouso sem redefinir
o orçamento nem o uso dele. Os objetivos pausados, bloqueados, limitados,
concluídos e apagados continuam inativos.

Um **Reiniciar** ou **Retomar** explícito pausa um objetivo ativo antes de abrir a
sessão nativa. Use o indicador de pergunta **!** para responder a **Retomar este
objetivo?** na área de prompt. Escolher **Manter pausado** ou cancelar o deixa
pausado. Se um modelo salvo precisar ser substituído, escolha esse modelo antes
de retomar o objetivo.

## O que um ponto de controle de recuperação contém

Uma barreira de ponto de controle espera que os comandos anteriores com efeitos
e qualquer turno iniciado pelo harness terminem. Depois de admitida, ela congela
brevemente o novo despacho ACP em uma fronteira de eventos específica enquanto o
Mjolnir captura o estado necessário para um arquivo coerente.

O arquivo inclui:

- a transcrição canônica e o estado da sessão na fronteira capturada;
- os prompts na fila e as alterações de configuração na fila;
- o delta com commit de cada repositório e as alterações preparadas e não preparadas nos arquivos rastreados (adicione primeiro os arquivos não rastreados ao Git; arquivos ignorados não são mantidos);
- um conjunto de artefatos de sessão nativa do harness selecionado, filtrado por
  uma lista de permissões, incluindo o objetivo do Codex selecionado e o
  orçamento e a contabilidade dele; e
- manifestos que descrevem a sessão, o bundle, a procedência do destino, as
  versões e os hashes do conteúdo.

As credenciais e a configuração do harness são excluídas dos artefatos nativos
do ponto de controle. Elas são fornecidas novamente a partir do perfil
selecionado no lado do controlador quando um destino é retomado. As origens de
repositório que contêm credenciais embutidas também são rejeitadas ou ocultadas
no limite do arquivo.

O ponto de controle protege os espaços de trabalho do projeto. Os pacotes
instalados, o restante do diretório home do usuário do destino, `/tmp`, as
camadas do contêiner e outros arquivos fora do espaço de trabalho declarado do
projeto são efêmeros. Os diretórios anexados não substituem o armazenamento do
espaço de trabalho do projeto; copie os resultados duráveis para um repositório
do projeto ou faça push deles para um remoto.

### Arquivos temporários e recuperação do EC2 S3

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) contém arquivos temporários grandes, evidências e recibos. Ele é excluído do Git e dos espelhos de pontos de controle do daemon. Mover para outra máquina o transfere diretamente; Suspender o descarta após a confirmação de descarte do keep.

Em destinos EC2 Spot, `.mj/keep` é sincronizado com o S3 por padrão; em outros destinos EC2, ative com `keep_s3 = true` (a configuração do destino EC2; Automático a ativa no Spot) ou `mj ec2 create --keep-s3`. O bucket padrão, `mj-keep-<account-id>-<region>`, é criado quando necessário com acesso público bloqueado, criptografia AES-256 padrão, versionamento desativado e uma regra para cancelar uploads multipart incompletos após um dia. Altere-o com `keep_bucket = "s3://bucket[/prefix]"` ou `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` ou `--keep-bucket off` para desativar a sincronização, inclusive no Spot.

O daemon assina previamente URLs de curta duração com suas credenciais AWS e as envia pelo relay SSH; não é necessária uma função do IAM para a instância. O worker envia os arquivos alterados diretamente ao S3 na conexão, no fim de um turno, em alterações de referência ou commit do Git e em avisos de interrupção Spot, usando uploads multipart acima de 16 MiB; o daemon conclui esses uploads e exclui as chaves removidas. Após a perda do host EC2, a substituição automática ou `mj resume` em qualquer destino baixa os arquivos salvos e verifica seu SHA-256 antes de iniciar o worker. Uma falha no download ou na verificação interrompe Retomar antes do início do worker, impedindo que um diretório vazio sobrescreva o S3. A barreira após a perda do Spot preserva o prefixo; Suspender ou Destruir intencionalmente, ou Mover para um destino sem a mesma configuração de keep no S3, exclui o prefixo da sessão e os uploads multipart incompletos.

## Verificação antes da remoção

O destino constrói o arquivo e informa o SHA-256 dele. Depois da transferência,
o controlador compara os bytes recebidos com esse digest, valida a estrutura do
arquivo e o hash de cada conteúdo e registra a fronteira exata do diário e o
digest da fronteira que ele cobre. A restauração faz a mesma verificação de
estrutura e de conteúdo antes de alterar um destino.

Somente um arquivo verificado e instalado com sucesso avança o piso de
recuperação do worker. Se a exportação, a transferência, a verificação ou a
persistência falhar, o arquivo anterior permanece no lugar e o destino ativo
continua utilizável. O Mjolnir não remove um destino só porque houve uma
tentativa de ponto de controle.

## Salvar um ponto de controle de recuperação

A suspensão salva um ponto de controle de recuperação verificado antes de liberar o ambiente.
As sessões em execução publicam pontos de controle ao vivo incrementais no armazenamento local `session-mirrors/` do daemon na conexão do worker, no fim de um turno, em alterações de referência ou commit do Git, no aviso de interrupção do EC2 Spot e na suspensão explícita. O trabalho posterior ao último espelho publicado ainda pode ser perdido se o destino desaparecer. O comando explícito de ponto de controle foi removido.

Mover, reiniciar o agente e exportar uma sessão ativa como bundle continuam
usando os caminhos de ponto de controle existentes. Se o disco de um destino for
perdido permanentemente, o trabalho feito desde o último ponto de controle salvo
é perdido com ele; as reinicializações do daemon e as falhas do worker continuam
sendo recuperadas a partir do diário durável do worker enquanto o disco
sobreviver.

## Desconectar, suspender, destruir e retomar são diferentes

**Desconectar** fecha apenas o cliente atual. O daemon, o worker, o harness e a
fila continuam em execução. Na TUI, use `prefix+q`; executar `mj` depois
reconecta.

**Suspender a sessão…** (`prefix+shift+x`) preserva a sessão lógica. Uma
suspensão normal registra a intenção,
cria ou reutiliza com segurança um arquivo verificado, fecha e sela o relay na
fronteira capturada e só então remove exatamente o destino gerenciado. Se um
ponto de controle falhar, a suspensão falha sem destruir nada e pode ser tentada
novamente. Uma reinicialização do controlador pode continuar uma transição de
encerramento registrada anteriormente.

**Retomar** provisiona um novo destino selecionado, verifica e restaura o
arquivo, prepara novamente as credenciais atuais e reconecta a sessão lógica.
Você pode selecionar outro destino e outro perfil compatíveis. O fluxo de
retomada pergunta se o trabalho na fila arquivado deve ser iniciado ou
descartado.

**Mover** combina uma interrupção verificada, um ponto de controle, a remoção da
origem e a retomada em uma única operação pertencente ao daemon. Essa ação está
disponível para uma sessão ativa quando se altera o destino, o perfil ou ambos.
A preparação verifica a compatibilidade antes que o turno ativo seja
interrompido, e a confirmação reconhece explicitamente essa interrupção.

Uma movimentação que mantém o mesmo destino, os mesmos diretórios anexados e a
mesma alocação de recursos substitui apenas o harness, no lugar. O contêiner ou a
raiz do worker bare, o espaço de trabalho, os arquivos não rastreados e os
caches de compilação são mantidos; o daemon do worker antigo e o diretório home
do perfil são removidos dentro do ambiente existente, o novo perfil é preparado
ali e o estado do harness é restaurado a partir do ponto de controle. A memória
dos processos em execução ainda é perdida, porque o processo do harness antigo é
parado.

Uma movimentação que altera o destino continua reconstruindo o ambiente a partir
do ponto de controle. Esse tipo de movimentação não preserva a memória dos
processos em execução, os pacotes instalados, as camadas do contêiner nem
arquivos arbitrários fora do espaço de trabalho declarado.

Se uma troca no lugar falhar, ou se o daemon reiniciar enquanto ela é executada,
o Mjolnir não tenta de novo no lugar: ele libera o ambiente e deixa a sessão
parada com o ponto de controle verificado dela, para que você possa tentar a
movimentação novamente ou retomar com as configurações anteriores.

As mesmas regras de compatibilidade entre destino e perfil usadas pela retomada
continuam valendo.

A confirmação da movimentação lista os prompts e os comandos de configuração na
fila. Descartar é o padrão e restaura o destino ocioso. Se você escolher
Iniciar, o daemon espera que o destino esteja verificadamente pronto antes de
admitir em ordem os comandos mantidos. Um prompt ativo interrompido nunca é
reproduzido.

O dimensionamento de recursos é herdado da origem, a menos que quem fez a
chamada o limpe explicitamente; os diretórios anexados continuam fixos no espaço
de trabalho. Uma movimentação cancelada ou com falha que mantém um ponto de
controle é exibida com Tentar mover novamente e Retomar com as configurações
anteriores. Se a admissão na fila já tiver começado, a recuperação mantém o
mesmo destino durável e a mesma escolha da fila e recusa a reprodução em um relay
substituto.

Quando o mesmo harness é selecionado, o Mjolnir restaura o estado de sessão
nativa dele, filtrado por uma lista de permissões, e verifica se a sessão nativa
esperada foi aberta. Quando o harness muda, o Mjolnir inicia uma nova sessão
nativa e gera, a partir da transcrição canônica, um resumo de transição de
tamanho limitado e sem ferramentas. O trabalho na fila que você escolhe manter é
reproduzido no novo relay.

**Requisitos do resumo de transição entre harness.**

O resumo de transição é uma inferência direta, sem ferramentas. O Mjolnir
seleciona um perfil configurado com um modelo utilitário utilizável e considera a
cota dele antes da preferência de provedor. Dentro da mesma classe de cota, a
preferência é Codex GPT Luna, Muse Spark, Grok, Kimi e, por fim, um perfil
DeepSeek que execute o modelo DeepSeek Flash mais recente: um perfil
DeepSeek-no-Codex ou um perfil DSH cuja URL base seja o próprio
`api.deepseek.com` da DeepSeek e cuja `DEEPSEEK_API_KEY` esteja definida.
Um perfil Codex da Z.ai (GLM) não é um modelo utilitário. As versões dos modelos
são resolvidas a partir dos catálogos ao vivo dos provedores. Os perfis do Claude não são modelos utilitários: uma configuração só com o Claude
precisa de outro perfil compatível antes que o resumo de transição entre harness possa funcionar.

A conversa visível e o estado declarado do repositório sobrevivem a uma troca de
harness; o estado privado do harness não é traduzido para o histórico nativo de
outro harness. Mover restaura o harness a partir do ponto de controle em vez de
transferir processos ativos, mantendo ou não o ambiente.

**Destruir a sessão…** remove permanentemente o registro da sessão, o ambiente e
o arquivo de recuperação, sem criar um novo ponto de controle. O Mjolnir indexa a
conversa no índice de histórico antes de remover o registro. A conversa
arquivada continua pesquisável e pode servir de ponto de partida para uma nova
sessão por meio de `mj resume --history <id>`, mas não pode restaurar a cópia de
trabalho excluída nem os arquivos que nunca receberam push nem foram exportados.

Um clone gerenciado independente é dono das próprias branches. A suspensão
verifica um ponto de controle antes de excluir o clone, e Retomar o recria a
partir da origem e do trabalho Git salvo. Destruir remove essa cópia de
recuperação e pode descartar trabalho que não recebeu push. As sessões mais
antigas com árvores de trabalho vinculadas mantêm a branch delas no repositório
de origem; a caixa de diálogo de destruição delas também pode excluir essa
branch.

Quando uma suspensão falha, **Descartar as alterações desde o ponto de
controle…** é mais restrito: exige um arquivo verificado existente, pula o novo
ponto de controle, remove o destino atual e deixa a sessão retomável a partir
desse arquivo mais antigo. Ele pede confirmação uma segunda vez antes de ser
executado. Qualquer trabalho posterior a esse arquivo pode ser perdido.

Os comandos de sessão e as telas de confirmação são descritos em
[Ciclo de vida das sessões](/pt-br/sessions/).

## O que sobrevive a uma falha

| Falha ou ação | O que acontece |
| --- | --- |
| A TUI se desconecta ou o navegador é fechado | O worker, o harness e a fila durável continuam |
| `mj daemon stop` ou reinicialização do controlador | Os workers de destino desconectados continuam; um novo daemon se reconecta e se atualiza a partir dos diários deles |
| O host controlador está indisponível | Os workers remotos podem continuar o trabalho já na fila; os destinos locais ainda dependem de esse host continuar no ar |
| O processo do worker morre ou deixa de responder | O Mjolnir faz o diagnóstico, reinicia um worker confirmado como morto ou sem resposta e recupera o estado do relay a partir do snapshot e do diário no destino |
| O destino é perdido | Retomar pode recuperar pelo espelho verificado mais recente no controlador |
| Interrupção do EC2 Spot | O aviso IMDSv2 aciona o envio do espelho e, quando ativado, do keep ao S3; `--auto-replace` também provisiona uma substituição e retoma as sessões |
| O estado do controlador perde o rastro de um destino gerenciado ainda em execução | `mj recover scan` pode encontrar o órfão e `mj recover adopt` pode adicioná-lo de volta |

Se o histórico nativo do provedor tiver desaparecido e não existir nenhum ponto
de controle de recuperação correspondente, Retomar deixa a sessão em `Error` e
mantém a cópia de trabalho e a transcrição do Mjolnir. Tentar `mj resume`
novamente não recria esse histórico. Resgate a cópia de trabalho para uma nova
sessão como descrito em
[O histórico nativo está ausente, mas a cópia de trabalho sobreviveu](/pt-br/troubleshooting/#o-histórico-nativo-está-ausente-mas-a-cópia-de-trabalho-sobreviveu).

O Mjolnir é conservador com as reinicializações ao vivo: ele não mata um worker
só porque uma conexão falhou. Ele distingue um worker morto, um handshake sem
resposta, um worker que ainda está recuperando o diário dele e um processo ativo
cujo transporte está temporariamente indisponível.

Para encontrar recursos gerenciados não rastreados:

```console
mj recover scan --json
mj recover adopt --session <session-id> --target <target-id>
```

Se o armazenamento do daemon foi perdido e o worker não guarda mais o diário
dele desde o início, a adoção espera um momento de inatividade e recupera o
estado operacional atual do worker nesse ponto. Toda a transcrição até esse
corte de recuperação é omitida, incluindo os eventos não confirmados que ainda
podem ser lidos no worker. A transcrição recuperada mostra “Histórico anterior à
recuperação indisponível.” A adoção avança a confirmação do worker até o corte,
de modo que esses eventos omitidos podem então ser descartados. A conversa
nativa do agente, a configuração atual, as perguntas pendentes e o trabalho na
fila são preservados. Os workers cujo diário ainda chega até o início restauram,
em vez disso, a transcrição completa.

Os recursos mais antigos sem os metadados de propriedade atuais podem também
exigir `--profile` e `--bundle`. A adoção é preferível à destruição quando o
recurso pode conter trabalho que não está em um arquivo de recuperação. Consulte
o fluxo de recuperação em [Solução de problemas](/pt-br/troubleshooting/).

## Os upgrades esperam um worker inativo

Na inicialização, o daemon captura os binários de worker disponíveis. Ele usa
esses mesmos builds para novas sessões, recuperação e upgrades até reiniciar;
recompilar ou substituir arquivos no disco não altera os workers de um daemon em
execução. Reinicie o daemon para adotar os builds de worker recém-instalados.

O daemon compara cada worker conectado com o build capturado. Um worker
desatualizado é substituído no lugar
somente em um momento de inatividade: nenhum prompt ativo, turno autônomo do
harness, prompt na fila, ferramenta em primeiro plano, shell do usuário, terminal
do agente, comando em segundo plano ou barreira de ponto de controle.

Substituir um worker também encerra a ponte ACP dele, de modo que uma sessão que
nunca fica inativa mantém o worker atual em vez de sacrificar trabalho em
andamento. Os upgrades que falham são tentados novamente com um backoff
limitado. A próxima retomada de uma sessão parada sempre provisiona um novo
destino e instala o worker capturado pelo daemon.

Os protocolos de relay e os esquemas de arquivo têm versão. Um build que não
consegue entender com segurança um formato armazenado informa um erro explícito
de compatibilidade em vez de tentar uma conversão parcial. Mantenha o
controlador atualizado antes de confiar em um arquivo de longa duração para a recuperação
de desastres.
