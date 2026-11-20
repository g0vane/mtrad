package translate

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Padrões do disjuntor. Com eles, uma pane que não passa sozinha gasta cerca de
// 45 minutos de espera (30 s, 1 min, 2, 4, 8 e três vezes 10 min) antes de o
// motor parar; um erro solto não pausa nada.
const (
	defaultBreakerFailures  = 10
	defaultBreakerPause     = 30 * time.Second
	defaultBreakerMaxPause  = 10 * time.Minute
	defaultBreakerMaxPauses = 8

	// breakerSlice é o maior sono seguido de quem espera a pausa terminar.
	breakerSlice = time.Second
)

// BreakerConfig é o disjuntor de um motor: depois de várias falhas de pedido
// seguidas ele pausa todos os workers do motor, com espera que dobra a cada
// pausa sem recuperação, e para o motor se o servidor não voltar.
//
// Só conta falha do pedido (erro de rede, HTTP 5xx, 429 sem Retry-After). Erro
// de um texto (resposta cortada por max_tokens, 4xx, saída vazia) não conta: o
// servidor respondeu, o problema é do texto.
type BreakerConfig struct {
	Failures  int           // falhas seguidas que abrem o disjuntor (0 = 10; negativo desliga)
	Pause     time.Duration // primeira pausa (0 = 30 s); dobra a cada pausa sem recuperação
	MaxPause  time.Duration // teto de cada pausa (0 = 10 min; nunca menor que Pause)
	MaxPauses int           // pausas seguidas, sem nenhum pedido ter dado certo, até o motor parar (0 = 8)
}

func (c BreakerConfig) withDefaults() BreakerConfig {
	if c.Failures == 0 {
		c.Failures = defaultBreakerFailures
	}
	if c.Pause <= 0 {
		c.Pause = defaultBreakerPause
	}
	if c.MaxPause <= 0 {
		c.MaxPause = defaultBreakerMaxPause
	}
	if c.MaxPause < c.Pause {
		c.MaxPause = c.Pause
	}
	if c.MaxPauses <= 0 {
		c.MaxPauses = defaultBreakerMaxPauses
	}
	return c
}

// breaker guarda o estado de um motor e é compartilhado pelos workers dele. Um
// *breaker nil não faz nada (disjuntor desligado).
type breaker struct {
	name   string
	cfg    BreakerConfig
	notice func(string)
	now    func() time.Time

	mu      sync.Mutex
	streak  int       // falhas de pedido seguidas
	pauses  int       // pausas seguidas sem nenhum pedido ter dado certo
	until   time.Time // enquanto não passar daqui, o motor está pausado
	stopped string    // motivo da parada; vazio se o motor ainda trabalha
}

// newBreaker devolve nil se o disjuntor está desligado (Failures negativo).
func newBreaker(name string, cfg BreakerConfig, notice func(string)) *breaker {
	if cfg.Failures < 0 {
		return nil
	}
	return &breaker{name: name, cfg: cfg.withDefaults(), notice: notice, now: time.Now}
}

func (b *breaker) say(msg string) {
	if b.notice != nil {
		b.notice(msg)
	}
}

// wait segura quem vai pedir enquanto o motor está pausado. Devolve o motivo se
// o motor parou (nesse caso ninguém deve pedir mais). Se ctx for cancelado,
// volta na hora com vazio: o pedido seguinte já vê o cancelamento.
func (b *breaker) wait(ctx context.Context) string {
	if b == nil {
		return ""
	}
	for {
		b.mu.Lock()
		stopped, d := b.stopped, b.until.Sub(b.now())
		b.mu.Unlock()
		if stopped != "" {
			return stopped
		}
		if d <= 0 {
			return ""
		}
		// dorme em fatias: a pausa pode ter sido estendida, ou cancelada por um
		// pedido que deu certo (ok), enquanto dormíamos; o laço confere de novo
		if d > breakerSlice {
			d = breakerSlice
		}
		if sleepCtx(ctx, d) != nil {
			return ""
		}
	}
}

// ok registra um pedido que o servidor respondeu (mesmo que com erro de texto).
func (b *breaker) ok() {
	if b == nil {
		return
	}
	b.mu.Lock()
	recovered := b.pauses > 0
	b.streak, b.pauses = 0, 0
	b.until = time.Time{}
	b.mu.Unlock()
	if recovered {
		b.say(fmt.Sprintf("translate: motor %s voltou a responder; seguindo", b.name))
	}
}

// fail registra um pedido que falhou. Se isso abrir o disjuntor, pausa o motor;
// se o motor já esgotou as pausas, devolve o motivo da parada.
func (b *breaker) fail(err error) (stop string) {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	if b.stopped != "" {
		stop = b.stopped
		b.mu.Unlock()
		return stop
	}
	b.streak++
	// abaixo do limite, ou já pausado por outro worker (a falha de um pedido que
	// estava a caminho quando o disjuntor abriu não abre outra pausa)
	if b.streak < b.cfg.Failures || b.now().Before(b.until) {
		b.mu.Unlock()
		return ""
	}
	// a série continua depois da pausa: a primeira falha depois dela (o pedido de
	// teste) abre a pausa seguinte, sem precisar contar tudo de novo
	b.pauses++
	var msg string
	if b.pauses > b.cfg.MaxPauses {
		b.stopped = fmt.Sprintf("o servidor não respondeu a %d pedidos seguidos, nem depois de %d pausas (último erro: %s)", b.streak, b.cfg.MaxPauses, err)
		stop, msg = b.stopped, fmt.Sprintf("translate: motor %s parado: %s", b.name, b.stopped)
	} else {
		d := b.pauseFor(b.pauses)
		b.until = b.now().Add(d)
		// a ação vem primeiro: o mtrad logs corta as linhas em 160 caracteres
		msg = fmt.Sprintf("translate: motor %s pausado por %s (pausa %d de %d antes de parar): %d pedidos seguidos falharam; último erro: %s",
			b.name, d.Round(time.Second), b.pauses, b.cfg.MaxPauses, b.streak, err)
	}
	b.mu.Unlock()
	b.say(msg)
	return stop
}

// pauseFor devolve a espera da n-ésima pausa seguida (n começa em 1).
func (b *breaker) pauseFor(n int) time.Duration {
	d := b.cfg.Pause
	for i := 1; i < n && d < b.cfg.MaxPause; i++ {
		d *= 2
	}
	if d > b.cfg.MaxPause {
		d = b.cfg.MaxPause
	}
	return d
}
