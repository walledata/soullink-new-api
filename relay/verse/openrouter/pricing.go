package openrouter

import (
	"regexp"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/shopspring/decimal"
)

type tariff struct{ prompt, completion decimal.Decimal }

type estimate struct {
	rule          string
	input, output int
	usd           decimal.Decimal
}

// Limit exponents before decimal arithmetic to avoid unbounded scaling on corrupt input.
var unitPrice = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]{1,3})?$`)

func parseTariff(raw common.RawMessage) (tariff, error) {
	var fields document
	var t tariff
	if common.Unmarshal(raw, &fields) != nil {
		return t, invalidCatalog
	}
	for name, target := range map[string]*decimal.Decimal{"prompt": &t.prompt, "completion": &t.completion} {
		v := fields[name]
		if len(v) == 0 || len(v) > 128 {
			return t, invalidCatalog
		}
		price := common.JsonRawMessageToString(v)
		if !unitPrice.MatchString(price) {
			return t, invalidCatalog
		}
		d, e := decimal.NewFromString(price)
		if e != nil || d.IsNegative() {
			return t, invalidCatalog
		}
		*target = d
	}
	return t, nil
}

func (t tariff) quote(text, model string) estimate {
	var e estimate
	switch {
	case t.prompt.IsPositive() && t.completion.IsPositive():
		e.rule = "tokens"
		e.input = service.CountTokenInput(text, model)
		e.output = 250
	case t.prompt.IsPositive():
		e.rule = "characters"
		e.input = utf8.RuneCountInString(text)
	case t.completion.IsPositive():
		e.rule = "seconds"
		e.output = 10
	default:
		e.rule = "free"
	}
	e.usd = t.prompt.Mul(decimal.NewFromInt(int64(e.input))).Add(t.completion.Mul(decimal.NewFromInt(int64(e.output))))
	return e
}
