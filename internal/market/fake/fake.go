package fake

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/market"
)

type Fake struct {
	mu       sync.Mutex
	quotes   map[string]market.Quote
	quoteErr map[string]error
	infos    map[string]market.SecurityInfo
	infoErr  map[string]error
	days     []time.Time
	calErr   error
}

func New() *Fake {
	return &Fake{quotes: map[string]market.Quote{}, quoteErr: map[string]error{}, infos: map[string]market.SecurityInfo{}, infoErr: map[string]error{}}
}

func (f *Fake) SetQuote(q market.Quote) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quotes[q.Symbol] = q
	f.quoteErr[q.Symbol] = nil
}

func (f *Fake) SetQuoteError(symbol string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quoteErr[symbol] = err
}

func (f *Fake) SetInfo(info market.SecurityInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infos[info.Symbol] = info
	f.infoErr[info.Symbol] = nil
}

func (f *Fake) SetInfoError(symbol string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infoErr[symbol] = err
}

func (f *Fake) SetCalendar(days []time.Time, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.days = append([]time.Time(nil), days...)
	f.calErr = err
}

func (f *Fake) Quote(ctx context.Context, symbol string) (market.Quote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.quoteErr[symbol]; err != nil {
		return market.Quote{}, err
	}
	q, ok := f.quotes[symbol]
	if !ok {
		return market.Quote{}, errors.New("quote not found")
	}
	return q, nil
}

func (f *Fake) SecurityInfo(ctx context.Context, symbol string) (market.SecurityInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.infoErr[symbol]; err != nil {
		return market.SecurityInfo{}, err
	}
	i, ok := f.infos[symbol]
	if !ok {
		return market.SecurityInfo{}, errors.New("security info not found")
	}
	return i, nil
}

func (f *Fake) TradingDays(ctx context.Context, start, end time.Time) ([]time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calErr != nil {
		return nil, f.calErr
	}
	var out []time.Time
	for _, d := range f.days {
		if !d.Before(start) && !d.After(end) {
			out = append(out, d)
		}
	}
	return out, nil
}

var _ market.QuoteSource = (*Fake)(nil)
var _ market.CalendarSource = (*Fake)(nil)
