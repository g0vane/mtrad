package translate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// servidorCaido imita o que os logs de 02/11 mostram: o servidor responde, mas
// com HTTP 500 em todo pedido.
func servidorCaido([]Item) ([]Result, error) {
	return nil, &statusError{Code: 500, Msg: "prediction aborted, token repeat limit reached"}
}

// avisos junta os avisos do disjuntor (vêm de vários workers).
type avisos struct {
	mu   sync.Mutex
	msgs []string
}

func (a *avisos) add(m string) {
	a.mu.Lock()
	a.msgs = append(a.msgs, m)
	a.mu.Unlock()
}

func (a *avisos) all() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.msgs, "\n")
}

func TestDisjuntorPausaEContinuaQuandoOServidorVolta(t *testing.T) {
	out, _ := newOut(t)
	var n int32
	// os 5 primeiros pedidos falham; do sexto em diante o servidor responde
	fe := &fakeEngine{name: "e", batch: 1, fn: func(items []Item) ([]Result, error) {
		if atomic.AddInt32(&n, 1) <= 5 {
			return servidorCaido(items)
		}
		return okAll("[pt] ")(items)
	}}
	av := &avisos{}
	er := EngineRun{Engine: fe, Workers: 1, Breaker: BreakerConfig{Failures: 3, Pause: 30 * time.Millisecond, MaxPause: 100 * time.Millisecond, MaxPauses: 6}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond, Notice: av.add}
	start := time.Now()
	st, err := Execute(context.Background(), jobs(6, "e"), o)
	if err != nil {
		t.Fatal(err)
	}
	// id000 gasta as 3 tentativas (falhas 1 a 3, a 3ª abre a pausa de 30 ms);
	// id001 falha na 1ª (pausa de 60 ms) e na 2ª (pausa de 100 ms, o teto) e
	// passa na 3ª; os outros quatro passam de primeira
	if st.Translated != 5 || st.Failed != 1 {
		t.Fatalf("esperava 5 traduzidos e 1 falho: %+v", st)
	}
	if len(st.Stopped) != 0 {
		t.Fatalf("o motor voltou, não devia parar: %+v", st.Stopped)
	}
	if d := time.Since(start); d < 180*time.Millisecond {
		t.Fatalf("as pausas (30+60+100 ms) não foram cumpridas: %v", d)
	}
	msgs := av.all()
	if !strings.Contains(msgs, "pausado por") || !strings.Contains(msgs, "voltou a responder") {
		t.Fatalf("faltou avisar a pausa ou a volta:\n%s", msgs)
	}
}

func TestDisjuntorComOMotorOpenAIEServidorHTTP(t *testing.T) {
	// o motor openai de verdade, contra um servidor que responde como nos logs de
	// 02/11 (HTTP 500 "token repeat limit reached") nos 4 primeiros pedidos e
	// depois volta ao normal
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 4 {
			http.Error(w, "prediction aborted, token repeat limit reached", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	eng, err := NewEngine("llm", EngineConfig{Type: "openai", BaseURL: srv.URL, Model: "m"}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	out, _ := newOut(t)
	av := &avisos{}
	er := EngineRun{Engine: eng, Workers: 1, Breaker: BreakerConfig{Failures: 3, Pause: 20 * time.Millisecond, MaxPause: 50 * time.Millisecond}}
	o := Options{Engines: map[string]EngineRun{"llm": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond, Notice: av.add}
	st, err := Execute(context.Background(), jobs(5, "llm"), o)
	if err != nil {
		t.Fatal(err)
	}
	// id000 gasta as 3 tentativas (falhas 1 a 3: abre a pausa de 20 ms); id001
	// falha na 1ª (4ª falha: pausa de 40 ms) e passa na 2ª; os outros passam
	if st.Translated != 4 || st.Failed != 1 || len(st.Stopped) != 0 {
		t.Fatalf("%+v", st)
	}
	if msgs := av.all(); !strings.Contains(msgs, "token repeat limit reached") || !strings.Contains(msgs, "voltou a responder") {
		t.Fatalf("o aviso devia trazer o erro do servidor e a volta:\n%s", msgs)
	}
}

func TestDisjuntorParaOMotorQuandoOServidorNaoVolta(t *testing.T) {
	out, _ := newOut(t)
	fe := &fakeEngine{name: "e", batch: 1, fn: servidorCaido}
	av := &avisos{}
	er := EngineRun{Engine: fe, Workers: 2, Breaker: BreakerConfig{Failures: 3, Pause: 5 * time.Millisecond, MaxPause: 10 * time.Millisecond, MaxPauses: 3}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond, Notice: av.add}
	start := time.Now()
	st, _ := Execute(context.Background(), jobs(30, "e"), o)
	if time.Since(start) > 3*time.Second {
		t.Fatal("o motor devia ter parado logo")
	}
	if why := st.Stopped["e"]; !strings.Contains(why, "3 pausas") || !strings.Contains(why, "token repeat limit") {
		t.Fatalf("motivo da parada: %q", why)
	}
	if st.Translated != 0 {
		t.Fatalf("%+v", st)
	}
	// sem o disjuntor seriam 30 textos x 3 tentativas = 90 pedidos; aqui são as 3
	// falhas que abrem + (no máximo) 2 workers testando depois de cada uma das 3
	// pausas + os que estavam a caminho
	n := len(fe.calls)
	if n < 3 || n > 16 {
		t.Fatalf("pedidos ao servidor caído: %d (queria de 3 a 16, sem o disjuntor seriam 90)", n)
	}
	if !strings.Contains(av.all(), "parado:") {
		t.Fatalf("faltou avisar a parada:\n%s", av.all())
	}
}

func TestDisjuntorIgnoraErroDeTexto(t *testing.T) {
	// "resposta cortada por max_tokens": o servidor respondeu, o problema é do
	// texto. Nenhum desses erros pode abrir o disjuntor (pausa de 1 h: se abrir,
	// o contexto de 3 s estoura e o teste falha na hora).
	out, _ := newOut(t)
	fe := &fakeEngine{name: "e", batch: 1, fn: func(items []Item) ([]Result, error) {
		return []Result{{ID: items[0].ID, Err: errors.New("resposta cortada por max_tokens")}}, nil
	}}
	er := EngineRun{Engine: fe, Workers: 1, Breaker: BreakerConfig{Failures: 3, Pause: time.Hour}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := Execute(ctx, jobs(30, "e"), o)
	if err != nil {
		t.Fatalf("o disjuntor abriu por erro de texto: %v", err)
	}
	if st.Failed != 30 || len(st.Stopped) != 0 || len(fe.calls) != 90 {
		t.Fatalf("%+v, pedidos %d", st, len(fe.calls))
	}
}

func TestDisjuntorIgnoraErroComRetryAfter(t *testing.T) {
	// o servidor que manda Retry-After disse quando voltar; essa espera já é
	// tratada à parte e não conta como pane
	out, _ := newOut(t)
	fe := &fakeEngine{name: "e", batch: 1, fn: func([]Item) ([]Result, error) {
		return nil, &statusError{Code: 429, Msg: "devagar", RetryAfter: time.Millisecond}
	}}
	er := EngineRun{Engine: fe, Workers: 1, Breaker: BreakerConfig{Failures: 3, Pause: time.Hour}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := Execute(ctx, jobs(12, "e"), o)
	if err != nil {
		t.Fatalf("o disjuntor abriu por 429 com Retry-After: %v", err)
	}
	if st.Failed != 12 || len(st.Stopped) != 0 || len(fe.calls) != 36 {
		t.Fatalf("%+v, pedidos %d", st, len(fe.calls))
	}
}

func TestDisjuntorSoContaFalhasSeguidas(t *testing.T) {
	// falha, acerta, falha, acerta...: nunca duas seguidas, então com limite 2 o
	// disjuntor não abre (pausa de 1 h: se abrir, o teste falha em 3 s)
	out, _ := newOut(t)
	var n int32
	fe := &fakeEngine{name: "e", batch: 1, fn: func(items []Item) ([]Result, error) {
		if atomic.AddInt32(&n, 1)%2 == 1 {
			return servidorCaido(items)
		}
		return okAll("[pt] ")(items)
	}}
	er := EngineRun{Engine: fe, Workers: 1, Breaker: BreakerConfig{Failures: 2, Pause: time.Hour}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := Execute(ctx, jobs(10, "e"), o)
	if err != nil {
		t.Fatalf("o disjuntor abriu sem falhas seguidas: %v", err)
	}
	if st.Translated != 10 || st.Failed != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestDisjuntorPassaOQueSobrouParaAReserva(t *testing.T) {
	out, _ := newOut(t)
	main := &fakeEngine{name: "main", batch: 1, fn: servidorCaido}
	reserva := &fakeEngine{name: "reserva", batch: 1, fn: okAll("[reserva] ")}
	o := Options{Engines: map[string]EngineRun{
		"main":    {Engine: main, Workers: 2, Fallback: "reserva", Breaker: BreakerConfig{Failures: 2, Pause: 2 * time.Millisecond, MaxPause: 4 * time.Millisecond, MaxPauses: 2}},
		"reserva": {Engine: reserva, Workers: 1},
	}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	st, _ := Execute(context.Background(), jobs(10, "main"), o)
	if st.Translated != 10 || st.Failed != 0 {
		t.Fatalf("a reserva devia terminar o serviço: %+v", st)
	}
	if st.Stopped["main"] == "" {
		t.Fatal("o motivo da parada do motor principal devia continuar registrado")
	}
	if len(main.calls) > 12 {
		t.Fatalf("o motor caído recebeu %d pedidos", len(main.calls))
	}
}

func TestDisjuntorDesligado(t *testing.T) {
	out, _ := newOut(t)
	fe := &fakeEngine{name: "e", batch: 1, fn: servidorCaido}
	er := EngineRun{Engine: fe, Workers: 1, Breaker: BreakerConfig{Failures: -1}}
	o := Options{Engines: map[string]EngineRun{"e": er}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	st, _ := Execute(context.Background(), jobs(8, "e"), o)
	if st.Failed != 8 || len(st.Stopped) != 0 || len(fe.calls) != 24 {
		t.Fatalf("com o disjuntor desligado tudo se repete como antes: %+v, pedidos %d", st, len(fe.calls))
	}
}

func TestDisjuntorSemConfiguracaoUsaOsPadroes(t *testing.T) {
	// um erro solto nunca pausa: 8 textos falhando (24 pedidos) ficam abaixo dos
	// 10 seguidos do padrão só se houver sucesso no meio; aqui são todos falhas, então
	// o padrão (10) abre a pausa de 30 s. O contexto curto prova que abriu.
	out, _ := newOut(t)
	fe := &fakeEngine{name: "e", batch: 1, fn: servidorCaido}
	o := Options{Engines: map[string]EngineRun{"e": {Engine: fe, Workers: 1}}, Out: out, Errs: &errSink{}, Retries: 2, Backoff: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := Execute(ctx, jobs(8, "e"), o)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("com os padrões, 10 falhas seguidas devem pausar o motor por 30 s: %v", err)
	}
	if n := len(fe.calls); n != 10 {
		t.Fatalf("a pausa devia começar no 10º pedido, foram %d", n)
	}
}

func TestBreakerPausaDobraAteOTeto(t *testing.T) {
	b := newBreaker("e", BreakerConfig{}, nil) // padrões: 30 s, teto de 10 min
	var got []time.Duration
	for n := 1; n <= 7; n++ {
		got = append(got, b.pauseFor(n))
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pausa %d: %v, queria %v", i+1, got[i], want[i])
		}
	}
	// o teto nunca fica abaixo da primeira pausa
	if c := (BreakerConfig{Pause: time.Hour}).withDefaults(); c.MaxPause != time.Hour {
		t.Fatalf("teto: %v", c.MaxPause)
	}
}

func TestBreakerNilNaoFazNada(t *testing.T) {
	var b *breaker
	b.ok()
	if b.fail(errors.New("x")) != "" || b.wait(context.Background()) != "" {
		t.Fatal("disjuntor desligado não pode pausar nem parar")
	}
	if newBreaker("e", BreakerConfig{Failures: -1}, nil) != nil {
		t.Fatal("Failures negativo devia desligar")
	}
}

func TestDisjuntorNaConfiguracao(t *testing.T) {
	var ec EngineConfig
	if err := json.Unmarshal([]byte(`{"type":"echo","breaker_failures":-1,"breaker_pause_sec":5,"breaker_max_pauses":3}`), &ec); err != nil {
		t.Fatal(err)
	}
	want := BreakerConfig{Failures: -1, Pause: 5 * time.Second, MaxPauses: 3}
	if got := ec.breaker(); got != want {
		t.Fatalf("%+v, queria %+v", got, want)
	}
	if (EngineConfig{}).breaker() != (BreakerConfig{}) {
		t.Fatal("campos ausentes devem dar a configuração zero (padrões)")
	}
	ok := Config{Engines: map[string]EngineConfig{"a": {BreakerFailures: -1, BreakerPauseSec: 5, BreakerMaxPauses: 3}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Config{
		"pausa negativa":    {Engines: map[string]EngineConfig{"a": {BreakerPauseSec: -1}}},
		"max de pausas < 0": {Engines: map[string]EngineConfig{"a": {BreakerMaxPauses: -2}}},
	} {
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "breaker_") {
			t.Errorf("%s: devia recusar a configuração (erro: %v)", name, err)
		}
	}
}

func TestRunAvisosDoDisjuntorVaoParaAlertOuParaNotice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "prediction aborted, token repeat limit reached", http.StatusInternalServerError)
	}))
	defer srv.Close()
	texts := map[string]string{"a": "One", "b": "Two", "c": "Three", "d": "Four"}
	cfgOf := func(notice, alert func(string)) Config {
		return Config{
			Engines: map[string]EngineConfig{"llm": {Type: "openai", BaseURL: srv.URL, Model: "m", Workers: 1,
				BreakerFailures: 2, BreakerPauseSec: 1, BreakerMaxPauses: 1}},
			Retries: 1, BackoffMs: 1, Notice: notice, Alert: alert,
		}
	}
	// com Alert: o disjuntor fala por ele, e o Notice fica só com o resumo do plano
	notices, alerts := &avisos{}, &avisos{}
	st, err := Run(context.Background(), writeWork(t, texts, "llm"), cfgOf(notices.add, alerts.add), &errSink{}, nil)
	if err != nil || st.Stopped["llm"] == "" {
		t.Fatalf("o motor devia parar pelo disjuntor: %v %+v", err, st)
	}
	if !strings.Contains(alerts.all(), "pausado por") || !strings.Contains(alerts.all(), "parado:") {
		t.Fatalf("faltou o aviso do disjuntor em Alert:\n%s", alerts.all())
	}
	if strings.Contains(notices.all(), "pausado") || !strings.Contains(notices.all(), "4 textos") {
		t.Fatalf("Notice devia ficar só com o plano:\n%s", notices.all())
	}
	// sem Alert: os avisos do disjuntor vão para Notice
	notices = &avisos{}
	if _, err := Run(context.Background(), writeWork(t, texts, "llm"), cfgOf(notices.add, nil), &errSink{}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(notices.all(), "pausado por") {
		t.Fatalf("sem Alert, o aviso devia ir para Notice:\n%s", notices.all())
	}
}
