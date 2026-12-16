---
title: Prioridade e cartões de decisão
description: Fazer a triagem dos cartões de decisão e das notificações na Prioridade, com suporte a Web Push e ao modo ausente.
sourceHash: "01f06d609a98"
---

O Mjolnir reúne as decisões e a atenção das sessões na **Prioridade**, no dashboard do terminal e na [interface web](/pt-br/web-viewer/). **Atividade** é um fluxo cronológico e rolável, com os itens mais recentes primeiro, de cartões de decisão totalmente expandidos, notificações, formulários, atualizações importantes e falhas; em caso de empate, os cartões de decisão vêm antes das notificações. **Decisões** mostra os cartões de decisão abertos, totalmente expandidos e agrupados por sessão, com as setas Anterior e Próxima para passar de um a outro. Perguntas em prosa não relacionadas continuam visíveis ao lado dos cartões abertos.

## Cartões de decisão

Os agentes de nível superior usam `propose_decision` para apresentar um título imutável e de uma a nove opções rotuladas com suas consequências, uma recomendação opinativa, Markdown estruturado e tabelas comparativas, além de perguntas e respostas de contexto pré-carregadas com citações. O `append_decision_context` adiciona evidências ou perguntas e respostas sem alterar as opções; o `withdraw_decision` retira um cartão. Em uma consulta de revisão pausada, o agente propõe um cartão com opções adaptadas aos achados; retirá-lo deixa a revisão pausada até que um substituto seja respondido. Subagentes gerenciados e orquestradores não recebem essas ferramentas: eles se reportam ao agente líder deles.

Escolha uma opção, envie uma Resposta rápida em linha ou dispense um cartão elegível. A resposta entra na caixa de correio durável da sessão como entrada confiável do usuário: ela chega a um agente em execução no próximo limite entre chamadas de ferramenta quando há hooks configurados, ou desperta imediatamente uma sessão ociosa. Os agentes podem continuar trabalhos independentes enquanto você decide. Os cartões de decisão funcionam independentemente do classificador de turnos GLiDE.

Em uma consulta de revisão, **Perguntar (manter pausa)** envia sua resposta rápida como pergunta e mantém o cartão aberto. O agente pode adicionar a resposta ao cartão. No terminal, Alt+k pergunta mesmo com uma opção destacada. **Orientar e retomar** envia uma instrução e libera a revisão. Enter confirma a opção destacada no terminal ou, sem opção destacada, envia sua resposta e retoma a revisão.

## Prioridade no terminal e na interface web

A Prioridade fica fixada no topo da lista Sessões do terminal, com uma contagem de itens em espera. A visualização de altura total dela permite rolar o fluxo Atividade ou Decisões, responder em linha ou ir para a sessão. No terminal, `Alt+a` alterna entre as abas e `Alt+[` / `Alt+]` percorrem as decisões. A navegação da interface web abre a **Prioridade** em `/#priority`; `/#notifications` e `/#notifications/<id>` continuam como aliases transparentes para favoritos e URLs do Web Push. Os formulários continuam pendentes até serem respondidos; as notificações elegíveis podem ser dispensadas. As confirmações de leitura dos clientes são separadas.

O percurso de atenção de `prefix+o` seleciona primeiro as falhas, depois as sessões inacessíveis, as sessões aguardando entrada e as respostas não lidas em todos os espaços de trabalho. **Configurações → Avançado → Ordem das sessões → Prioridade** é um layout separado da lista de sessões.

## Alertas do terminal

No dashboard do terminal, abra **Configurações → Notificações**. Esses valores ficam em `config.toml`, na seção `[notify]`:

```toml
[notify]
mode = "terminal"       # "off", "terminal", or "system"
bell = true
delay_seconds = 2
title = true
```

`mode = "terminal"` é o padrão e usa o sinal sonoro do terminal. Ele funciona via SSH e em multiplexadores de terminal que repassam o sinal sonoro. `mode = "system"` usa o auxiliar de notificações do sistema operacional local: `osascript` no macOS, `notify-send` no Linux ou uma notificação toast do PowerShell no Windows. `mode = "off"` desativa esses alertas do cliente de terminal. `bell` controla o sinal sonoro de forma independente, inclusive se ele acompanha uma notificação do sistema. `delay_seconds` é o número de segundos durante os quais uma sessão precisa continuar precisando de atenção antes que um alerta seja emitido; o atraso padrão filtra as solicitações que o próprio agente responde. `title` controla de forma independente as contagens de itens em espera e não lidos no título da janela do terminal, inclusive quando `mode` está desativado.

Esses alertas pertencem ao cliente de terminal conectado. Eles não alteram a [Prioridade](#prioridade-no-terminal-e-na-interface-web), a atenção do daemon nem as assinaturas de push do navegador.

## Ficar ausente

Escolha **Ficar ausente** na paleta de comandos (ou **Ficar ausente** na Prioridade da interface web, ou na barra de título do [aplicativo para desktop](/pt-br/desktop/#ficar-ausente)) para definir como ausente a presença do operador, que pertence ao daemon. A presença é persistida no banco de dados do daemon, portanto fechar a janela do terminal ou a aba do navegador não a apaga. Enquanto você está ausente, um agente que faz uma pergunta ou precisa de permissão é instruído a continuar um trabalho útil, se possível. Se ele repetir a mesma solicitação, ela aguarda por você e aparece na tela de ausência. Quando voltar, retorne pela tela de ausência, desative o modo ausente na Prioridade da interface web ou execute `mj daemon afk off`.

Você pode definir **Configurações → Avançado → Ausente automaticamente após (minutos)** ou `advanced.auto_afk_minutes` em `config.toml`. O padrão é `0`, que desativa a ausência automática. Um valor positivo ativa o modo ausente após essa quantidade de minutos sem entrada informada do operador. O dashboard do terminal, a interface web e o aplicativo para desktop informam atividade enquanto estão abertos: qualquer tecla pressionada, clique, colagem ou digitação neles reinicia o temporizador. Para alterar a presença do daemon a partir de um script, use `mj daemon afk on`, `mj daemon afk off` ou `mj daemon afk status`.

Os cartões de decisão abertos continuam abertos no modo ausente. Os agentes líderes recebem os avisos confiáveis `OperatorAway` e `OperatorBack` e podem usar um padrão reversível quando apropriado. O modo ausente não silencia as notificações. As solicitações que aguardam por você continuam aparecendo nas visualizações de Prioridade do terminal e da web. Enquanto você está ausente, o worker responde à primeira pergunta ACP ou solicitação de permissão de cada tipo e pede ao agente que continue, mesmo quando o Jev está desativado. O Jev é consultado nas perguntas seguintes para dizer se uma nova pergunta difere de uma já respondida; com o Jev desativado, as solicitações seguintes aguardam por você.

## Web Push

O Web Push envia uma notificação ao navegador ou ao dispositivo quando uma sessão precisa de atenção, mesmo quando a interface web não está aberta. Ative-o pelo banner de push em **Prioridade** ou em **Configurações → Notificações**. Cada perfil de navegador e cada dispositivo tem a própria assinatura. Em Configurações, você pode desativar a assinatura do dispositivo atual ou enviar a ele uma notificação de teste. O status informa se este navegador tem permissão, uma assinatura ativa e uma rota de entrega funcionando. Dispensar o banner apenas oculta a oferta; isso não faz a assinatura nem desativa o push.

O Web Push exige um contexto seguro no navegador, as APIs Notifications e Push do navegador e um service worker ativo. Use HTTPS; o navegador pode considerar seguro o HTTP simples no loopback apenas nesse mesmo dispositivo, portanto ele não torna segura a conexão de um celular remoto. Um certificado HTTPS do Tailscale ou um certificado TLS configurado explicitamente fornece HTTPS para dispositivos remotos. No iOS, abra o site no Safari, use **Adicionar à Tela de Início** e ative as notificações no Web App instalado.

Uma notificação push abre a sessão correspondente na interface web. Se a interface web já estiver aberta, o clique coloca o foco nela e navega dentro do aplicativo, de modo que um rascunho não enviado é preservado.

## Supressão, privacidade e solução de problemas

`[notify]` controla os alertas do cliente de terminal. Ele não liga nem desliga o Web Push. A ativação do Web Push e a permissão do navegador são por dispositivo. `mj new --ignore-notifications` (também disponível como **Iniciar com as notificações ignoradas** ao criar uma sessão) suprime as notificações dessa sessão; isso não suspende a sessão nem a impede de pedir uma entrada. A interface web e o terminal também permitem dispensar uma notificação específica ou marcar como lidas as respostas concluídas. As dispensas são sincronizadas pelo daemon; as confirmações de leitura são por cliente. Nenhuma das duas equivale a silenciar todas as notificações futuras.

O daemon cria e armazena a chave privada de assinatura VAPID no diretório de dados local dele. Ele armazena o endpoint do Web Push e as chaves de criptografia de cada navegador no banco de dados local dele, para poder entregar mensagens push criptografadas. O payload criptografado contém um título, um corpo de mensagem curto, um link para a sessão na interface web e identificadores usados para atualizar a notificação correspondente. O serviço de push do navegador vê o endpoint de destino e os metadados de entrega; o payload do Web Push é criptografado para a assinatura do navegador. Trate o banco de dados do daemon e a assinatura do navegador como dados sensíveis. Os limites de confiança e os fluxos de dados completos estão descritos em [Segurança](/pt-br/security/).

Se os alertas não chegarem:

- Para o sinal sonoro do terminal ou o alerta da área de trabalho, verifique **Configurações → Notificações**, as permissões de notificação do terminal ou do sistema operacional e se um multiplexador de terminal ou um terminal remoto repassa os eventos de sinal sonoro. `mode = "system"` também exige que o auxiliar da plataforma esteja disponível.
- Para o push, abra **Configurações → Notificações → Notificações push** e verifique o status. Use **Enviar um teste** para distinguir um problema de entrega de um alerta de sessão ausente. Se a permissão do navegador for negada, primeiro permita as notificações nas configurações de site desse navegador.
- Confirme que a página é carregada por HTTPS para dispositivos remotos. Um endereço local `http://127.0.0.1` só pode ser usado por um navegador no controlador; ele não fornece acesso remoto seguro. Consulte [Acesso à interface web](/pt-br/web-viewer/) para configurar HTTPS e o Tailscale.
- No iOS, use o Web App da Tela de Início. Uma aba normal do Safari não oferece o suporte a push necessário.
- Verifique o status do Jev se uma solicitação ambígua, somente em texto, não foi classificada como necessitando de atenção. Formulários explícitos e falhas registradas não dependem do Jev. Consulte [Sessões](/pt-br/sessions/) e [Solução de problemas](/pt-br/troubleshooting/).

Para o esquema de configuração completo, consulte [Configuração](/pt-br/configuration/); para saber como o acesso pelo navegador é protegido, consulte [Interface web](/pt-br/web-viewer/).
