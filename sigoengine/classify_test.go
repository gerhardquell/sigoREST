package sigoengine

import "testing"

// mammouthBudgetBody ist der echte Body aus dem Journal vom 2026-10-08
// (LiteLLM-Gateway hinter Mammouth): HTTP 429, aber kein Rate-Limit,
// sondern ein erschöpftes User-Budget.
const mammouthBudgetBody = `{"error":{"message":"ExceededBudget: User=93085 over budget. Spend=21.67904175, Budget=20.81356348856591","type":"budget_exceeded","param":null,"code":"429"}}`

func TestClassifyHTTPError_BudgetExceeded429IsQuotaNotRetryable(t *testing.T) {
	e := classifyHTTPError(429, mammouthBudgetBody, nil)
	if e.Type != ErrQuotaExceeded {
		t.Fatalf("Type = %q, want %q", e.Type, ErrQuotaExceeded)
	}
	if e.IsRetryable() {
		t.Fatal("Budget-Fehler darf nicht wiederholt werden")
	}
}

// mammouthTeamLimitBody: echter Body vom 2026-12-01, HTTP 422 (3-Stunden-Limit des Teams).
const mammouthTeamLimitBody = `{"error":{"message":"ExceededBudget: you reached the 3-hour spend limit your team owner set for you: $1.02 spent of $1.00 over the last 3 hours.","type":"budget_exceeded","param":null,"code":"422"}}`

func TestClassifyHTTPError_BudgetExceeded422IsQuota(t *testing.T) {
	e := classifyHTTPError(422, mammouthTeamLimitBody, nil)
	if e.Type != ErrQuotaExceeded {
		t.Fatalf("Type = %q, want %q", e.Type, ErrQuotaExceeded)
	}
	if e.IsRetryable() {
		t.Fatal("Budget-Fehler darf nicht wiederholt werden")
	}
}

func TestClassifyHTTPError_OpenAIInsufficientQuotaIsQuota(t *testing.T) {
	body := `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`
	if e := classifyHTTPError(429, body, nil); e.Type != ErrQuotaExceeded {
		t.Fatalf("Type = %q, want %q", e.Type, ErrQuotaExceeded)
	}
}

func TestClassifyHTTPError_Plain429StaysRateLimit(t *testing.T) {
	e := classifyHTTPError(429, `{"error":{"message":"Rate limit reached, slow down"}}`, nil)
	if e.Type != ErrRateLimit || !e.IsRetryable() {
		t.Fatalf("Type = %q retryable=%v, want %q retryable", e.Type, e.IsRetryable(), ErrRateLimit)
	}
}
