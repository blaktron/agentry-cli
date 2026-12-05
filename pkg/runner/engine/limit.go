package engine

// The limits a run can be stopped at, as a LimitReached names them.
const (
	LimitTime  = "time"
	LimitTurns = "turns"
	LimitCost  = "cost"
)

// LimitReached is the failure of a run stopped at one of its limits. Its
// words are the failure's own; Limit names the limit, and Managed says
// this computer's managed settings held the limit below what the run asked
// for, so only their administrator can raise it.
type LimitReached struct {
	Limit   string
	Managed bool
	err     error
}

func (e *LimitReached) Error() string {
	if e.err == nil {
		return "the run reached its " + e.Limit + " limit"
	}
	return e.err.Error()
}
func (e *LimitReached) Unwrap() error { return e.err }

// limitReached is err as the run's stop at limit.
func limitReached(p *Params, limit string, err error) error {
	held := p.Budgets
	asked := held
	if p.askedBudgets != nil {
		asked = *p.askedBudgets
	}
	managed := false
	switch limit {
	case LimitTime:
		managed = held.TimeoutSeconds > 0 && held.TimeoutSeconds != asked.TimeoutSeconds
	case LimitTurns:
		managed = held.MaxTurns > 0 && held.MaxTurns != asked.MaxTurns
	case LimitCost:
		managed = held.MaxCostUSD > 0 && held.MaxCostUSD != asked.MaxCostUSD
	}
	return &LimitReached{Limit: limit, Managed: managed, err: err}
}
