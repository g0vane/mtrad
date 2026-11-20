# Disjuntor no `translate`

Este documento registra a alteração que acrescentou um disjuntor ao `translate`:
depois de muitos pedidos seguidos com falha, o motor pausa, espera cada vez mais
e, se o servidor não voltar, para. Tudo em Go, só com a biblioteca padrão.

## Por que

Nos logs de 02/11/2026 (veja `claude/relatorio-logs-2026-11-05.md`), duas panes do
servidor deixaram o mtrad pedindo por cerca de 3 h 40 min (170 min + 51 min) sem
traduzir quase nada: 2.746 erros seguidos na execução das 12:41, 92,2% de falha.
O código tentava cada texto 3 vezes (espera de 2 s e depois 4 s) e passava ao
próximo, sem nunca parar nem pausar por mais tempo.

## O que mudou

| Parte | Onde | O que faz |
|---|---|---|
| Disjuntor | `internal/translate/breaker.go` | Conta falhas de pedido seguidas por motor, pausa os workers, dobra a pausa e para o motor se o servidor não volta. |
| Ligação | `internal/translate/queue.go` | `runPending` espera o disjuntor antes de cada pedido (antes do limitador) e registra se o servidor respondeu ou falhou. `Execute` cria um disjuntor por motor, válido em todas as passagens. |
| Configuração | `internal/translate/engine.go`, `run.go` | Campos `breaker_failures`, `breaker_pause_sec` e `breaker_max_pauses` em cada motor. |
| Aviso | `internal/translate/run.go`, `cmd/mtrad/main.go` | Campo novo `Config.Alert`: pausa, volta e parada vão por ele (sem `Alert`, vão para `Notice`). No terminal saem por `stderr`, o fluxo do progresso, **num único `Write`** com `\r\x1b[K` na frente: o `runlog` separa `stdout` e `stderr` em dois pipes, e dois `Write` seguidos chegavam ao terminal fora de ordem. |
| Registro | `internal/runlog/runlog.go` | Ao gravar uma linha, tira o `\x1b[K` do começo. Sem isso o aviso entrava no `run-*.log` como `\x1b[Ktranslate: …`, e o `mtrad logs` (que procura `translate:` por prefixo, com no máximo 11 letras antes do `:`) deixava de listá-lo. Também limpa a última linha de progresso do registro. |
| Exemplo | `mtrad.example.json` | O motor `llm` mostra os três campos com os valores padrão. |

## Como funciona

- **Conta** como falha o pedido que não teve resposta: erro de rede, tempo esgotado, HTTP 5xx e 429 **sem** `Retry-After`. É o caso do `HTTP 500: prediction aborted, token repeat limit reached` dos logs.
- **Não conta**: erro de um texto (`resposta cortada por max_tokens`, 4xx, saída vazia), conta errada de resultados e erro com `Retry-After`. Nesses casos o servidor respondeu ou disse quando voltar. Por isso o texto `3d8cb4a72413a639`, que estoura `max_tokens`, não abre o disjuntor.
- **Seguidas**: qualquer pedido que o servidor responde zera a contagem.
- **Abre** quando chega a `breaker_failures` falhas seguidas. Todos os workers do motor esperam. Depois da pausa, o primeiro pedido é o teste: se falha, abre a pausa seguinte (o dobro, até 10 min); se dá certo, o motor segue e a contagem zera.
- **Para** quando a pausa número `breaker_max_pauses + 1` seria aberta, sem nenhum pedido ter dado certo. O motor vira `Stopped` com o motivo (que inclui o último erro). O que sobrou segue o caminho que já existia: vai para o motor `fallback`, se houver; senão fica sem tradução e o resumo mostra "motor X parou … (rode de novo para continuar)".
- **Avisos**: três mensagens, sempre começando pela ação (o `mtrad logs` corta as linhas em 160 caracteres): `translate: motor llm pausado por 1s (pausa 1 de 3 antes de parar): 3 pedidos seguidos falharam; último erro: …`, `translate: motor llm voltou a responder; seguindo` e `translate: motor llm parado: o servidor não respondeu a 9 pedidos seguidos, nem depois de 3 pausas (último erro: …)`. Aparecem no terminal, no `run-*.log` e no resumo do `mtrad logs`.
- **Progresso**: o que já foi traduzido está gravado em `translated.jsonl` e no cache a cada texto, então parar não perde nada. Um texto que gastou as 3 tentativas durante a pane fica de fora do arquivo e é pedido de novo na próxima execução, como antes.

## Padrões e como mudar

| Campo | Padrão | Efeito |
|---|---|---|
| `breaker_failures` | 10 | Falhas de pedido seguidas que abrem o disjuntor. `-1` desliga. |
| `breaker_pause_sec` | 30 | Primeira pausa. Dobra a cada pausa sem recuperação, até 10 min. |
| `breaker_max_pauses` | 8 | Pausas seguidas sem recuperação até o motor parar. |

Com os padrões, uma pane que não passa gasta cerca de **45 min** de espera (30 s,
1, 2, 4, 8 e três vezes 10 min) antes de o motor parar. Para esperar mais
(servidor que volta sozinho depois de horas), suba `breaker_max_pauses`: com
`20` são cerca de 2 h 45 min.

## Decisões e limites (leia antes de confiar nos números)

- **Os padrões (10, 30 s, 8) são escolha minha**, não saem dos logs. A ideia: um erro solto nunca pausa, e uma pausa errada custa só 30 s, enquanto uma pane ignorada custou horas. Ajuste ao seu servidor.
- **Não conferi se a rajada de 05/11 (00:50 a 01:10, 108 erros em 39 IDs) teria aberto o disjuntor**: não tenho os `requests-*.jsonl`. Se abrisse, custaria uma ou duas pausas curtas (30 s e 1 min), e o relatório diz que ela passou sozinha.
- **Vários textos ruins seguidos** (por exemplo 4 textos que dão HTTP 500 sempre, com 1 worker e sem nenhum sucesso no meio) abrem uma pausa de 30 s. Com 2 workers é raro: o sucesso do outro zera a contagem.
- **Parar em 45 min pode ser cedo demais** para quem deixa rodar a noite toda e o servidor volta depois. É o botão `breaker_max_pauses`.
- **O disjuntor é por motor**, não por texto. Um motor parado não recomeça do zero quando recebe o que sobrou de outro motor.
- **Trocar de motor no setup** refaz o bloco do motor e perde os `breaker_*` ajustados à mão (como já acontece com `workers` e limites). Trocar só o modelo do mesmo motor preserva.

## Como foi testado

### Testes de unidade (`go test ./... -race`, 26 pacotes no `main` `efca362`)

`internal/translate/breaker_test.go`, mais um teste em `internal/runlog`:

- pausa e volta: servidor que falha 5 pedidos e recupera (confere o tempo das pausas e os avisos);
- o motor `openai` de verdade contra um servidor HTTP local que responde `HTTP 500: prediction aborted, token repeat limit reached` nos 4 primeiros pedidos e depois volta;
- parada: servidor que nunca volta (de 3 a 16 pedidos, contra 90 sem o disjuntor);
- não conta erro de texto, nem 429 com `Retry-After`, nem falhas não seguidas;
- o que sobrou vai para o motor reserva; `breaker_failures: -1` desliga; sem configuração valem os padrões;
- pausa dobra até o teto de 10 min; campos da configuração em JSON e validação;
- `Run`: os avisos vão para `Alert` (ou para `Notice`, se `Alert` não existir);
- `runlog`: o aviso que limpa a linha entra no registro sem código de controle e começa por `translate:`.

Provei que os testes pegam o defeito: com o disjuntor desligado por dentro, 5 testes reprovam; contando erro com `Retry-After`, 1 reprova; sem zerar a contagem no sucesso, 1 reprova; sem tirar o `\x1b[K` no `runlog`, 1 reprova.

### Ponta a ponta: o binário `mtrad run` de verdade, num pseudo-terminal

Instância falsa do Prism (60 textos), servidores HTTP falsos controlados por arquivo (`up`, `down`, `ok:N`, `ratelimit`) e um worker falso. Pausas de 1 s no lugar de 30 s, para o teste não demorar. **55 verificações, todas ok**, com o binário normal e com o compilado com `-race` (nenhuma corrida, nenhuma saída com código 66).

| Cenário | O que mostrou |
|---|---|
| S1 pane que passa | Pausas de 1, 2 e 4 s medidas no servidor; "voltou a responder"; 58 de 60 na 1ª execução e 60 de 60 na 2ª; **nenhum texto pedido duas vezes** (60 respostas 200 no total). |
| S2 pane que não passa | O servidor morre depois de 15 pedidos: o motor **parou em 7,3 s com 10 pedidos ao servidor morto**; os 15 estavam gravados; com o servidor de volta, a 2ª execução fez os 45 que faltavam, sem repetir nenhum; validação aprovou 60. |
| S3 mesma pane, disjuntor desligado | 135 pedidos com erro e 14,0 s: o comportamento antigo (45 textos x 3 tentativas). |
| S4 motor reserva | O principal parou; a reserva respondeu os 60. |
| S5 Ctrl+C na pausa | Pausa de 30 s configurada; o `mtrad` saiu em 0,7 s. |
| S6 motor `worker` | Worker que morre a cada pedido: parou com 14 quedas; depois de voltar, 60 de 60. |
| S7 `libretranslate` (lotes de 8) | Parou com 8 pedidos (os lotes se dividem ao falhar, mesmo assim poucos); com 429 + `Retry-After: 1` o disjuntor **não** abriu (6 pedidos = 2 lotes x 3 tentativas). |
| S8 texto que o servidor sempre corta | 3 tentativas nesse texto, sem pausa; os outros 60 traduzidos. |
| S9 padrões | Sem nenhum `breaker_*` no arquivo: abriu na 10ª falha, pausa de 30 s, "pausa 1 de 8". |

Os testes de ponta a ponta acharam **dois defeitos meus**, já corrigidos: (1) o aviso grudava na linha de progresso, por causa dos dois pipes do `runlog`; (2) a mensagem começava pela parte longa e o `mtrad logs` a cortava antes do "pausado por".

## O que não foi testado

- **Contra um servidor de verdade** (Ollama, llama-server) com uma pane real. O erro `token repeat limit reached` não dá para provocar sob demanda; os servidores falsos devolvem o mesmo HTTP 500 dos logs. Há um roteiro abaixo.
- As pausas de **30 s** a **10 min** (os testes usam 1 s). O código é o mesmo, e o S9 confirma só o valor da primeira pausa.
- A interface em tela cheia (`mtrad ui`): com `cfg.progress` preenchido o aviso vai por `fmt.Println` para o registro, como os outros; só li o código.
- O terminal do **Windows** e do macOS: o aviso usa `\r\x1b[K` (a linha de progresso do `main` usa só `\r`); só rodei no Linux. Não repeti a compilação para os outros sistemas sobre o `main`.
- O motor `ct2` real (Python com CTranslate2): usei um worker falso com o mesmo protocolo.

## O que não entrou (e o que os testes mostraram, sem eu ter mexido)

Estes comportamentos **já existiam** antes do disjuntor. Apareceram nos testes e ficam para outro passo:

- **`run` sem nenhum texto traduzido termina com código 1 e `erro: não há nenhum texto para empacotar`.** Se a pane pega o começo da execução (S5, S6, S7), o motivo verdadeiro ("motor llm parou: …") fica só nas linhas de cima e a última linha do terminal e do registro fala de outra coisa.
- **Motor principal parou, mas a reserva terminou tudo** (S4): o resumo diz "motor llm parou … (rode de novo para continuar)" e "terminou incompleto", com código 3, embora estejam os 60. Vem da regra `len(st.Stopped) > 0`; com o disjuntor isso passa a acontecer mais.
- **Fim da tradução:** a linha de progresso e o resumo se misturam (`faltam ~0 stranslate: 58 traduzidos`): o `\n` sai por `stderr` e o resumo por `stdout`, em pipes diferentes.
- O `partialKeeper` continua guardando só o primeiro resultado parcial (item 3 do relatório de logs).
- Nenhuma mudança na validação, nos 503 textos reprovados nem no `max_tokens` do texto `3d8cb4a72413a639`.

## Roteiro para testar no seu computador (Ollama de verdade)

1. Aplique o patch e compile (`./build.sh`).
2. No `mtrad.json`, no motor do Ollama, use valores curtos só para o teste: `"breaker_failures": 3, "breaker_pause_sec": 5, "breaker_max_pauses": 3`.
3. Rode `mtrad run -i <instância> -c mtrad.json -w <pasta> -limit 40`.
4. **Com a tradução andando**, pare o Ollama (feche o app ou dê Ctrl+C no `ollama serve`). Esperado: um aviso `motor … pausado por 5s`, depois 10 s e 20 s, e por fim `motor … parado: …`.
5. Suba o Ollama de novo e repita o comando: deve continuar do ponto onde parou, sem refazer o que já estava traduzido.
6. Para ver a volta: pare o Ollama, espere o primeiro aviso de pausa e suba-o antes do terceiro. Esperado: `motor … voltou a responder; seguindo`.
7. `mtrad logs` deve listar os avisos.

Volte os valores ao padrão (apague os três campos) depois do teste.

## Pesquisa e erros

- Nenhum site foi aberto: li só o código e os dois documentos do projeto. O patch foi feito primeiro sobre o branch `marcas-classes` e **refeito sobre o `main` `efca362`** (que também serve para o `a00d1fe`, a v0.9.0: os dois commits entre eles não tocam estes arquivos). Na troca de base houve 3 conflitos (`queue.go`, `run.go`, `main.go`), todos por causa do medidor de velocidade (`Meter`) do branch `hardware-motores`, que ainda não está no `main`; resolvi tirando as linhas do medidor. O disjuntor **não depende** dos branches `hardware-motores` e `marcas-classes`.
- Defeitos meus achados nos testes e corrigidos: o aviso grudado na linha de progresso e a mensagem cortada pelo `mtrad logs` (descritos acima). Falhas do meu roteiro de teste, sem relação com o código: uma expectativa errada de código de saída (eu esperava 3, o `pack` dava 1) e o `-n` do `mtrad logs` (começa em 0).
- Uma edição não casou por indentação e foi refeita; o `gofmt` realinhou `EngineConfig` e `Config`.
