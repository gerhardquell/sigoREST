//**********************************************************************
//      sigoengine/engine.go
//**********************************************************************
//  Autor    : Gerhard Quell - gquell@skequell.de
//  CoAutor  : claude sonnet 4.6
//  Copyright: 2025 Gerhard Quell - SKEQuell
//  Erstellt : 20260219
//**********************************************************************
// Beschreibung: Shared Engine Package für sigoEngine CLI und sigoREST
//               Exportiert alle relevanten Typen und Funktionen.
//               Thread-safe für parallele REST-Server Nutzung.
//**********************************************************************

package sigoengine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// **********************************************************************
// Konstanten
const (
	DEFAULT_TEMPERATURE float64 = 1.0
	DEFAULT_MAX_TOKENS  int     = 0
	DEFAULT_TIMEOUT     int     = 180
)

// **********************************************************************
// Fehlercodes
const (
	ErrConfigNotFound   = "CONFIG_NOT_FOUND"
	ErrAPIKeyMissing    = "API_KEY_MISSING"
	ErrAPIFailed        = "API_FAILED"
	ErrInvalidInput     = "INVALID_INPUT"
	ErrSessionError     = "SESSION_ERROR"
	ErrCircuitOpen      = "CIRCUIT_OPEN"
	ErrUnexpectedFormat = "UNEXPECTED_FORMAT"
	// Neue Fehlercodes für typisierte Fehlerbehandlung
	ErrRateLimit   = "RATE_LIMIT"
	ErrAuthFailed  = "AUTH_FAILED"
	ErrTimeout     = "TIMEOUT"
	ErrServerError = "SERVER_ERROR"
	ErrClientError = "CLIENT_ERROR"
	// ErrQuotaExceeded: Provider-Budget/Kontingent erschöpft (z.B. LiteLLM
	// "budget_exceeded", OpenAI "insufficient_quota"). Kommt oft als HTTP 429,
	// ist aber kein Rate-Limit — ein Retry ändert nichts bis zum Budget-Reset.
	ErrQuotaExceeded = "QUOTA_EXCEEDED"
)

// **********************************************************************
// SigoError - strukturierter Fehlertyp
type SigoError struct {
	Code    string                 `json:"code"`
	Message string                 `json:"message"`
	Err     error                  `json:"error,omitempty"`
	Fields  map[string]interface{} `json:"fields,omitempty"`
}

func (e *SigoError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// NewError erstellt einen strukturierten Fehler
func NewError(code, message string, err error, fields map[string]interface{}) *SigoError {
	return &SigoError{Code: code, Message: message, Err: err, Fields: fields}
}

// **********************************************************************
// APIError - Typisierter Fehler mit HTTP-Status für verbesserte Fehlerbehandlung

type APIError struct {
	Type       string // "rate_limit", "auth_failed", "timeout", "server_error", "client_error"
	StatusCode int
	Message    string
	RetryAfter time.Duration
	Err        error
}

func (e *APIError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s (HTTP %d): %v", e.Type, e.Message, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("[%s] %s (HTTP %d)", e.Type, e.Message, e.StatusCode)
}

// IsRetryable bestimmt, ob ein Retry bei diesem Fehler sinnvoll ist
func (e *APIError) IsRetryable() bool {
	switch e.Type {
	case ErrRateLimit, ErrTimeout, ErrServerError:
		return true
	case ErrAuthFailed, ErrClientError, ErrQuotaExceeded:
		return false
	default:
		return false
	}
}

// ToSigoError konvertiert APIError zu SigoError für Kompatibilität
func (e *APIError) ToSigoError() *SigoError {
	return NewError(e.Type, e.Message, e.Err, map[string]interface{}{
		"status_code": e.StatusCode,
		"retry_after": e.RetryAfter.Seconds(),
	})
}

// ClassifyError klassifiziert einen Fehler als APIError
func ClassifyError(err error) *APIError {
	if err == nil {
		return nil
	}

	// Prüfe ob es bereits ein APIError ist
	if apiErr, ok := err.(*APIError); ok {
		return apiErr
	}

	// Versuche aus SigoError zu extrahieren
	if sigoErr, ok := err.(*SigoError); ok {
		return &APIError{
			Type:    sigoErr.Code,
			Message: sigoErr.Message,
			Err:     sigoErr.Err,
		}
	}

	// Timeout-Errors erkennen
	if strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "deadline exceeded") {
		return &APIError{
			Type:    ErrTimeout,
			Message: "Request timeout",
			Err:     err,
		}
	}

	// Default: nicht klassifizierbar
	return &APIError{
		Type:    ErrAPIFailed,
		Message: err.Error(),
		Err:     err,
	}
}

// quotaExceededMarkers erkennen ein erschöpftes Budget im Fehler-Body:
// LiteLLM-Gateways (Mammouth) senden type "budget_exceeded" + Message
// "ExceededBudget: ...", OpenAI-kompatible Provider "insufficient_quota".
// Mammouth meldet das 3-Stunden-Team-Limit als HTTP 422 (seit 2026-12).
var quotaExceededMarkers = []string{"budget_exceeded", "ExceededBudget", "insufficient_quota"}

func isQuotaExceededBody(body string) bool {
	for _, m := range quotaExceededMarkers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

// classifyHTTPError klassifiziert HTTP-Status-Codes als APIError
func classifyHTTPError(statusCode int, message string, err error) *APIError {
	switch {
	case (statusCode == 429 || statusCode == 402 || statusCode == 422) && isQuotaExceededBody(message):
		return &APIError{
			Type:       ErrQuotaExceeded,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	case statusCode == 429:
		return &APIError{
			Type:       ErrRateLimit,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	case statusCode == 401 || statusCode == 403:
		return &APIError{
			Type:       ErrAuthFailed,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	case statusCode == 408 || statusCode == 504:
		return &APIError{
			Type:       ErrTimeout,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	case statusCode >= 500:
		return &APIError{
			Type:       ErrServerError,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	case statusCode >= 400:
		return &APIError{
			Type:       ErrClientError,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	default:
		return &APIError{
			Type:       ErrAPIFailed,
			StatusCode: statusCode,
			Message:    message,
			Err:        err,
		}
	}
}

// **********************************************************************
// Logging System - thread-safe
type LogLevel int

const (
	DEBUG LogLevel = iota
	INFO
	WARN
	ERROR
	FATAL
)

// LogConfig hält die Logging-Konfiguration thread-safe
type LogConfig struct {
	mu       sync.RWMutex
	level    LogLevel
	jsonMode bool
	quiet    bool
}

var globalLogConfig = &LogConfig{level: INFO}

// SetLogLevel setzt den Log-Level (thread-safe)
func SetLogLevel(level LogLevel) {
	globalLogConfig.mu.Lock()
	defer globalLogConfig.mu.Unlock()
	globalLogConfig.level = level
}

// SetJSONMode aktiviert/deaktiviert JSON-Logging (thread-safe)
func SetJSONMode(enabled bool) {
	globalLogConfig.mu.Lock()
	defer globalLogConfig.mu.Unlock()
	globalLogConfig.jsonMode = enabled
}

// SetQuietMode aktiviert/deaktiviert Quiet-Mode (thread-safe)
func SetQuietMode(enabled bool) {
	globalLogConfig.mu.Lock()
	defer globalLogConfig.mu.Unlock()
	globalLogConfig.quiet = enabled
}

// ParseLogLevel konvertiert String zu LogLevel
func ParseLogLevel(s string) LogLevel {
	switch s {
	case "debug":
		return DEBUG
	case "warn":
		return WARN
	case "error":
		return ERROR
	case "fatal":
		return FATAL
	default:
		return INFO
	}
}

// LogEntry ist ein strukturierter Log-Eintrag
type LogEntry struct {
	Time    time.Time              `json:"time"`
	Level   string                 `json:"level"`
	PID     int                    `json:"pid"`
	Message string                 `json:"message"`
	Fields  map[string]interface{} `json:"fields,omitempty"`
}

func levelStr(level LogLevel) string {
	switch level {
	case DEBUG:
		return "DEBUG"
	case INFO:
		return "INFO"
	case WARN:
		return "WARN"
	case ERROR:
		return "ERROR"
	case FATAL:
		return "FATAL"
	default:
		return "UNKNOWN"
	}
}

func doLog(level LogLevel, msg string, fields map[string]interface{}) {
	globalLogConfig.mu.RLock()
	cfgLevel := globalLogConfig.level
	cfgJSON := globalLogConfig.jsonMode
	cfgQuiet := globalLogConfig.quiet
	globalLogConfig.mu.RUnlock()

	if level < cfgLevel {
		return
	}
	if cfgQuiet && level < ERROR {
		return
	}

	entry := LogEntry{
		Time:    time.Now(),
		Level:   levelStr(level),
		PID:     os.Getpid(),
		Message: msg,
		Fields:  fields,
	}

	if cfgJSON {
		data, _ := json.Marshal(entry)
		fmt.Fprintln(os.Stderr, string(data))
	} else {
		fmt.Fprintf(os.Stderr, "%s %-5s pid=%d: %s",
			entry.Time.Format(time.RFC3339), entry.Level, entry.PID, msg)
		for k, v := range fields {
			fmt.Fprintf(os.Stderr, " %s=%v", k, v)
		}
		fmt.Fprintln(os.Stderr)
	}
}

// LogDebug loggt auf DEBUG-Level
func LogDebug(msg string, fields ...map[string]interface{}) {
	var f map[string]interface{}
	if len(fields) > 0 {
		f = fields[0]
	}
	doLog(DEBUG, msg, f)
}

// LogInfo loggt auf INFO-Level
func LogInfo(msg string, fields ...map[string]interface{}) {
	var f map[string]interface{}
	if len(fields) > 0 {
		f = fields[0]
	}
	doLog(INFO, msg, f)
}

// LogWarn loggt auf WARN-Level
func LogWarn(msg string, fields ...map[string]interface{}) {
	var f map[string]interface{}
	if len(fields) > 0 {
		f = fields[0]
	}
	doLog(WARN, msg, f)
}

// LogError loggt auf ERROR-Level
func LogError(msg string, err error, fields ...map[string]interface{}) {
	allFields := make(map[string]interface{})
	if len(fields) > 0 {
		for k, v := range fields[0] {
			allFields[k] = v
		}
	}
	if err != nil {
		allFields["error"] = err.Error()
	}
	doLog(ERROR, msg, allFields)
}

// **********************************************************************
// Legacy Model Registry - wird zur Laufzeit aus CoreModels befüllt
// für Abwärtskompatibilität mit bestehendem Code
var MammothModels map[string]map[string]interface{}

// initMammothModels initialisiert die Legacy-Map aus der neuen Registry
func initMammothModels() {
	if MammothModels != nil {
		return
	}
	MammothModels = make(map[string]map[string]interface{})
	for _, m := range GetAllModels() {
		MammothModels[m.ID] = map[string]interface{}{
			"shortcode":       m.Shortcode,
			"endpoint":        m.Endpoint,
			"apikey":          m.APIKeyEnv,
			"max_tokens":      m.MaxInputTokens,
			"max_output":      m.MaxOutputTokens,
			"input_cost":      m.InputCost,
			"output_cost":     m.OutputCost,
			"min_temperature": m.MinTemperature,
			"max_temperature": m.MaxTemperature,
		}
	}
}

// **********************************************************************
// ProviderConfig beschreibt einen AI-Provider
type ProviderConfig struct {
	Endpoint string            `json:"endpoint"`
	Model    string            `json:"model"`
	APIKey   string            `json:"api_key"`
	Headers  map[string]string `json:"headers,omitempty"`
	Type     string            `json:"type"` // "anthropic","openai","custom","ollama"
}

// **********************************************************************
// Ollama Registry — wird zur Laufzeit via DiscoverOllamaModels befüllt

// OllamaModelInfo beschreibt ein lokal installiertes Ollama-Modell
type OllamaModelInfo struct {
	Shortcode     string // z.B. "ollama-llama3"
	OllamaName    string // z.B. "llama3:latest" (echter Ollama-Name)
	Size          int64  `json:"size"`
	ContextLength int    // aus /api/show, 0 wenn unbekannt
}

// fetchOllamaContextLength fragt POST /api/show für ein Modell ab und
// gibt die Context-Length zurück (0 wenn nicht verfügbar).
func fetchOllamaContextLength(endpoint, modelName string) int {
	client := &http.Client{Timeout: 5 * time.Second}

	type showReq struct {
		Name string `json:"name"`
	}
	body, _ := json.Marshal(showReq{Name: modelName})

	resp, err := client.Post(
		endpoint+"/api/show",
		"application/json",
		bytes.NewReader(body),
	)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()

	var result struct {
		ModelInfo map[string]interface{} `json:"modelinfo"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0
	}

	// Suche nach context_length in modelinfo (Feldname variiert je nach Modell-Typ)
	for k, v := range result.ModelInfo {
		if strings.HasSuffix(k, ".context_length") || k == "context_length" {
			switch val := v.(type) {
			case float64:
				return int(val)
			}
		}
	}
	return 0
}

var (
	ollamaRegistry   = make(map[string]OllamaModelInfo) // shortcode → info
	ollamaRegistryMu sync.RWMutex
)

// DiscoverOllamaModels fragt Ollama nach installierten Modellen.
// endpoint z.B. "http://localhost:11434"
// Gibt Anzahl gefundener Modelle zurück (0 wenn Ollama nicht läuft).
func DiscoverOllamaModels(endpoint string) int {
	type ollamaTag struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	type ollamaTagsResponse struct {
		Models []ollamaTag `json:"models"`
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(endpoint + "/api/tags")
	if err != nil {
		LogInfo("Ollama nicht erreichbar", map[string]interface{}{"endpoint": endpoint})
		return 0
	}
	defer resp.Body.Close()

	var tags ollamaTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		LogWarn("Ollama /api/tags Parse-Fehler", map[string]interface{}{"error": err.Error()})
		return 0
	}

	ollamaRegistryMu.Lock()
	defer ollamaRegistryMu.Unlock()

	// Alten Stand löschen (Modelle könnten entfernt worden sein)
	ollamaRegistry = make(map[string]OllamaModelInfo)

	for _, m := range tags.Models {
		// Shortcode: ":latest" weglassen, andere Tags als Suffix behalten
		// gemma3:12b → ollama-gemma3-12b
		// llama3.2-vision:latest → ollama-llama3.2-vision
		name := m.Name
		shortcode := "ollama-" + strings.ReplaceAll(name, ":", "-")
		if strings.HasSuffix(shortcode, "-latest") {
			shortcode = strings.TrimSuffix(shortcode, "-latest")
		}

		ctxLen := fetchOllamaContextLength(endpoint, m.Name)
		ollamaRegistry[shortcode] = OllamaModelInfo{
			Shortcode:     shortcode,
			OllamaName:    name,
			Size:          m.Size,
			ContextLength: ctxLen,
		}
		LogDebug("Ollama-Modell registriert", map[string]interface{}{
			"shortcode": shortcode, "model": name,
		})
	}

	LogInfo("Ollama Discovery abgeschlossen", map[string]interface{}{
		"endpoint": endpoint, "models": len(ollamaRegistry),
	})
	return len(ollamaRegistry)
}

// GetOllamaModels gibt eine Kopie der aktuellen Ollama-Registry zurück
func GetOllamaModels() map[string]OllamaModelInfo {
	ollamaRegistryMu.RLock()
	defer ollamaRegistryMu.RUnlock()
	result := make(map[string]OllamaModelInfo, len(ollamaRegistry))
	for k, v := range ollamaRegistry {
		result[k] = v
	}
	return result
}

// **********************************************************************
// PingProvider prüft ob ein Provider-Endpoint erreichbar ist.
// Sendet HEAD-Request; jeder HTTP-Response gilt als "erreichbar".
// Timeout: 5 Sekunden.
func PingProvider(endpoint string) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodHead, endpoint, nil)
	if err != nil {
		return fmt.Errorf("ping: ungültiger Endpoint %q: %w", endpoint, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ping: %s nicht erreichbar: %w", endpoint, err)
	}
	resp.Body.Close()
	// Jeder HTTP-Response (auch 4xx/5xx) = Server läuft
	return nil
}

// **********************************************************************
// LoadConfig lädt die Konfiguration für ein Modell aus der Registry + ENV
// unter Verwendung des Default-Kanals.
func LoadConfig(model string) (*ProviderConfig, error) {
	return LoadConfigWithChannel(model, nil)
}

// **********************************************************************
// UsageData - Token-Verbrauch aus Provider-Response
type UsageData struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	TotalTokens     int `json:"total_tokens"`
	CachedTokens    int `json:"cached_tokens,omitempty"`    // aus Provider-Cache gelesene Input-Tokens
	ReasoningTokens int `json:"reasoning_tokens,omitempty"` // Thinking-Anteil der Output-Tokens
}

// **********************************************************************
// ToolCallFunction beschreibt den aufgerufenen Funktionsnamen + Roh-Argumente
// (JSON-String, wie vom Provider geliefert — Parsing obliegt dem Aufrufer).
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall ist ein normalisierter Tool-Aufruf, unabhängig vom Provider-Format
// (OpenAI choices[0].message.tool_calls oder Anthropic content[].type=="tool_use").
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function ToolCallFunction `json:"function"`
}

// **********************************************************************
// Response - strukturierte API-Antwort
type Response struct {
	Model     string        `json:"model"`
	PID       int           `json:"pid"`
	Timestamp int64         `json:"timestamp"`
	Prompt    string        `json:"prompt,omitempty"`
	Response  string        `json:"response"`
	Error     string        `json:"error,omitempty"`
	Duration  time.Duration `json:"duration_ms"`
}

// **********************************************************************
// Message - eine Chat-Nachricht
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// **********************************************************************
// Session - Gesprächsverlauf
type Session struct {
	History []Message `json:"history"`
}

// LoadSession lädt eine Session aus einer JSON-Datei
func LoadSession(sessionID, model string) *Session {
	if sessionID == "" {
		return &Session{}
	}
	path := fmt.Sprintf(".sessions/%s-%s.json", model, sessionID)
	data, err := os.ReadFile(path)
	if err != nil {
		return &Session{}
	}
	var s Session
	json.Unmarshal(data, &s)
	return &s
}

// Save speichert eine Session auf Disk
func (s *Session) Save(sessionID, model string) {
	if sessionID == "" {
		return
	}
	os.MkdirAll(".sessions", 0755)
	path := fmt.Sprintf(".sessions/%s-%s.json", model, sessionID)
	data, _ := json.Marshal(s)
	os.WriteFile(path, data, 0644)
}

// ExtractTextFromContent extracts text from Content (string or Vision-Array)
func ExtractTextFromContent(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &items); err == nil {
		var texts []string
		for _, item := range items {
			if item.Type == "text" {
				texts = append(texts, item.Text)
			}
		}
		return strings.Join(texts, " ")
	}
	return string(raw)
}

// jsonEscapeString escapes a string for JSON embedding
func jsonEscapeString(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// AddMessage fügt eine Nachricht zur Session hinzu (max. 20)
// Speichert nur Text (keine Vision-Arrays) in Session-Dateien
func (s *Session) AddMessage(role, content string) {
	raw := json.RawMessage(`"` + jsonEscapeString(content) + `"`)
	s.History = append(s.History, Message{
		Role:    role,
		Content: raw,
	})
	if len(s.History) > 20 {
		s.History = s.History[len(s.History)-20:]
	}
}

// BuildMessages baut eine OpenAI-kompatible Messages-Liste auf
func (s *Session) BuildMessages(newPrompt string) []map[string]interface{} {
	var msgs []map[string]interface{}
	for _, m := range s.History {
		var contentValue interface{}
		if err := json.Unmarshal(m.Content, &contentValue); err != nil {
			contentValue = string(m.Content)
		}
		msgs = append(msgs, map[string]interface{}{
			"role": m.Role, "content": contentValue,
		})
	}
	msgs = append(msgs, map[string]interface{}{
		"role": "user", "content": newPrompt,
	})
	return msgs
}

// **********************************************************************
// CircuitBreaker Konstanten - konfigurierbar
const (
	DefaultCBThreshold   = 5
	DefaultCBWindow      = 60 * time.Second
	DefaultCBCooldown    = 10 * time.Second
	DefaultCBHalfOpenMax = 3
)

// CircuitBreakerState repräsentiert den Zustand des Circuit Breakers
type CircuitBreakerState int

const (
	CBStateClosed CircuitBreakerState = iota
	CBStateOpen
	CBStateHalfOpen
)

func (s CircuitBreakerState) String() string {
	switch s {
	case CBStateClosed:
		return "closed"
	case CBStateOpen:
		return "open"
	case CBStateHalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// CircuitBreakerConfig - Konfiguration für Enhanced Circuit Breaker
type CircuitBreakerConfig struct {
	Threshold   int           // Anzahl Fehler bevor Circuit öffnet
	Window      time.Duration // Zeitfenster für Fehlerzählung
	Cooldown    time.Duration // Zeit bis Half-Open nach Open
	HalfOpenMax int           // Max Requests in Half-Open State
}

// DefaultCircuitBreakerConfig gibt Standard-Konfiguration zurück
func DefaultCircuitBreakerConfig() *CircuitBreakerConfig {
	return &CircuitBreakerConfig{
		Threshold:   DefaultCBThreshold,
		Window:      DefaultCBWindow,
		Cooldown:    DefaultCBCooldown,
		HalfOpenMax: DefaultCBHalfOpenMax,
	}
}

// CircuitBreaker - verhindert Kaskaden-Fehler (Legacy, für Rückwärtskompatibilität)
type CircuitBreaker struct {
	failures  int
	lastFail  time.Time
	threshold int
	timeout   time.Duration
	mu        sync.Mutex
}

// NewCircuitBreaker erstellt einen neuen Circuit Breaker (Legacy)
func NewCircuitBreaker() *CircuitBreaker {
	return &CircuitBreaker{threshold: 3, timeout: 5 * time.Minute}
}

// Do führt fn aus, öffnet den Circuit bei zu vielen Fehlern
func (cb *CircuitBreaker) Do(fn func() error) error {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if time.Since(cb.lastFail) > cb.timeout {
		cb.failures = 0
	}
	if cb.failures >= cb.threshold {
		LogWarn("Circuit breaker open", map[string]interface{}{
			"failures": cb.failures, "threshold": cb.threshold,
		})
		return NewError(ErrCircuitOpen, "Circuit breaker open", nil, map[string]interface{}{
			"failures": cb.failures, "threshold": cb.threshold,
		})
	}

	err := fn()
	if err != nil {
		cb.failures++
		cb.lastFail = time.Now()
	} else {
		cb.failures = 0
	}
	return err
}

// IsOpen prüft ob der Circuit Breaker offen ist
func (cb *CircuitBreaker) IsOpen() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if time.Since(cb.lastFail) > cb.timeout {
		return false
	}
	return cb.failures >= cb.threshold
}

// Failures gibt die aktuelle Fehleranzahl zurück
func (cb *CircuitBreaker) Failures() int {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.failures
}

// **********************************************************************
// EnhancedCircuitBreaker - State-Machine mit zeitlichem Fenster
type EnhancedCircuitBreaker struct {
	config             *CircuitBreakerConfig
	state              CircuitBreakerState
	failures           []time.Time // Zeitstempel der Fehler im Window
	halfOpenAttempts   int
	lastStateChange    time.Time
	lastRequest        time.Time     // Zeitstempel des letzten Requests (Rate Limiting)
	minRequestInterval time.Duration // Mindestzeit zwischen Requests
	mu                 sync.RWMutex
}

// NewEnhancedCircuitBreaker erstellt einen neuen Enhanced Circuit Breaker
func NewEnhancedCircuitBreaker(config *CircuitBreakerConfig) *EnhancedCircuitBreaker {
	if config == nil {
		config = DefaultCircuitBreakerConfig()
	}
	return &EnhancedCircuitBreaker{
		config:             config,
		state:              CBStateClosed,
		failures:           make([]time.Time, 0),
		lastStateChange:    time.Now(),
		minRequestInterval: 100 * time.Millisecond, // Max 10 Requests/Sek pro Modell
	}
}

// State gibt den aktuellen Zustand zurück
func (cb *EnhancedCircuitBreaker) State() CircuitBreakerState {
	cb.mu.RLock()
	defer cb.mu.RUnlock()
	return cb.state
}

// cleanupOldFailures entfernt Fehler außerhalb des Zeitfensters
func (cb *EnhancedCircuitBreaker) cleanupOldFailures() {
	cutoff := time.Now().Add(-cb.config.Window)
	newFailures := make([]time.Time, 0)
	for _, t := range cb.failures {
		if t.After(cutoff) {
			newFailures = append(newFailures, t)
		}
	}
	cb.failures = newFailures
}

// Do führt fn aus mit State-Machine-Logik
func (cb *EnhancedCircuitBreaker) Do(fn func() error) error {
	cb.mu.Lock()

	// Prüfe ob wir von Open -> Half-Open wechseln können
	if cb.state == CBStateOpen {
		if time.Since(cb.lastStateChange) >= cb.config.Cooldown {
			LogInfo("Circuit breaker entering half-open", map[string]interface{}{
				"previous_failures": len(cb.failures),
			})
			cb.state = CBStateHalfOpen
			cb.halfOpenAttempts = 0
			cb.lastStateChange = time.Now()
		} else {
			cb.mu.Unlock()
			return NewError(ErrCircuitOpen, "Circuit breaker open", nil, map[string]interface{}{
				"cooldown_remaining": time.Since(cb.lastStateChange) - cb.config.Cooldown,
			})
		}
	}

	// In Half-Open: begrenzte Requests erlauben
	if cb.state == CBStateHalfOpen && cb.halfOpenAttempts >= cb.config.HalfOpenMax {
		cb.mu.Unlock()
		return NewError(ErrCircuitOpen, "Circuit breaker half-open, max attempts reached", nil, nil)
	}

	if cb.state == CBStateHalfOpen {
		cb.halfOpenAttempts++
	}

	cb.cleanupOldFailures()

	// Rate Limiting: Warte falls nötig
	if !cb.lastRequest.IsZero() {
		elapsed := time.Since(cb.lastRequest)
		if elapsed < cb.minRequestInterval {
			sleepTime := cb.minRequestInterval - elapsed
			LogDebug("Rate limiting: waiting", map[string]interface{}{
				"sleep_ms": sleepTime.Milliseconds(),
			})
			time.Sleep(sleepTime)
		}
	}
	cb.lastRequest = time.Now()
	cb.mu.Unlock()

	// Funktion ausführen
	err := fn()

	cb.mu.Lock()
	defer cb.mu.Unlock()

	if err != nil {
		// Fehler klassifizieren - nur retryable Fehler zählen
		apiErr := ClassifyError(err)
		if apiErr.IsRetryable() {
			cb.failures = append(cb.failures, time.Now())

			// Prüfe ob Circuit geöffnet werden muss
			if len(cb.failures) >= cb.config.Threshold {
				if cb.state != CBStateOpen {
					LogWarn("Circuit breaker opened", map[string]interface{}{
						"failures":  len(cb.failures),
						"threshold": cb.config.Threshold,
					})
					cb.state = CBStateOpen
					cb.lastStateChange = time.Now()
				}
			} else if cb.state == CBStateHalfOpen {
				// In Half-Open: sofort wieder auf Open
				cb.state = CBStateOpen
				cb.lastStateChange = time.Now()
				LogWarn("Circuit breaker re-opened from half-open", nil)
			}
		}
	} else {
		// Erfolg: bei Half-Open -> Closed, sonst Fehler zurücksetzen
		if cb.state == CBStateHalfOpen {
			LogInfo("Circuit breaker closed (recovered)", nil)
			cb.state = CBStateClosed
			cb.failures = make([]time.Time, 0)
			cb.lastStateChange = time.Now()
		} else if cb.state == CBStateClosed {
			// Im Closed State: alte Fehler bereinigen
			cb.cleanupOldFailures()
		}
	}

	return err
}

// IsOpen prüft ob der Circuit Breaker offen ist
func (cb *EnhancedCircuitBreaker) IsOpen() bool {
	cb.mu.RLock()
	defer cb.mu.RUnlock()
	if cb.state == CBStateOpen {
		// Prüfe ob Cooldown abgelaufen
		if time.Since(cb.lastStateChange) >= cb.config.Cooldown {
			return false // Würde bei Do() zu Half-Open wechseln
		}
		return true
	}
	return false
}

// Failures gibt die aktuelle Fehleranzahl im Zeitfenster zurück
func (cb *EnhancedCircuitBreaker) Failures() int {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.cleanupOldFailures()
	return len(cb.failures)
}

// GetStateDetails gibt detaillierte Informationen für Health Checks
func (cb *EnhancedCircuitBreaker) GetStateDetails() map[string]interface{} {
	cb.mu.RLock()
	defer cb.mu.RUnlock()

	return map[string]interface{}{
		"state":              cb.state.String(),
		"failures":           len(cb.failures),
		"threshold":          cb.config.Threshold,
		"window_seconds":     cb.config.Window.Seconds(),
		"cooldown_seconds":   cb.config.Cooldown.Seconds(),
		"half_open_max":      cb.config.HalfOpenMax,
		"half_open_attempts": cb.halfOpenAttempts,
		"last_state_change":  cb.lastStateChange.Format(time.RFC3339),
		"rate_limit_ms":      cb.minRequestInterval.Milliseconds(),
		"last_request":       cb.lastRequest.Format(time.RFC3339),
	}
}

// **********************************************************************
// RetryConfig - Konfiguration für Exponential Backoff
type RetryConfig struct {
	MaxRetries     int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	BackoffFactor  float64
}

// DefaultRetryConfig gibt Standard-Retry-Konfiguration zurück
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries:     3,
		InitialBackoff: 500 * time.Millisecond,
		MaxBackoff:     5 * time.Second,
		BackoffFactor:  2.0,
	}
}

// max gibt das Maximum von zwei time.Duration zurück
func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// RetryWithBackoff führt eine Funktion mit Exponential Backoff Retry aus
func RetryWithBackoff(ctx context.Context, config RetryConfig, fn func() error) error {
	backoff := config.InitialBackoff

	for attempt := 0; attempt <= config.MaxRetries; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}

		// Letzter Versuch oder kein Retry möglich
		if attempt == config.MaxRetries {
			return err
		}

		// Fehler klassifizieren
		apiErr := ClassifyError(err)

		// Kein Retry bei Client-Fehlern oder Auth-Fehlern
		if !apiErr.IsRetryable() {
			LogDebug("Retry skipped (non-retryable error)", map[string]interface{}{
				"error_type": apiErr.Type,
				"attempt":    attempt + 1,
			})
			return err
		}

		// Retry-After aus Rate-Limit-Fehler extrahieren
		sleepDuration := backoff
		if apiErr.Type == ErrRateLimit && apiErr.RetryAfter > 0 {
			sleepDuration = apiErr.RetryAfter
			LogDebug("Using Retry-After header", map[string]interface{}{
				"retry_after_seconds": sleepDuration.Seconds(),
			})
		}

		LogDebug("Retrying after error", map[string]interface{}{
			"error_type":      apiErr.Type,
			"attempt":         attempt + 1,
			"max_retries":     config.MaxRetries,
			"backoff_ms":      sleepDuration.Milliseconds(),
			"next_backoff_ms": minDuration(time.Duration(float64(backoff)*config.BackoffFactor), config.MaxBackoff).Milliseconds(),
		})

		// Warte mit Context-Respektierung
		select {
		case <-ctx.Done():
			return NewError(ErrTimeout, "Context cancelled during retry backoff", ctx.Err(), nil)
		case <-time.After(sleepDuration):
		}

		// Backoff verdoppeln (exponentiell), aber MaxBackoff nicht überschreiten
		backoff = minDuration(time.Duration(float64(backoff)*config.BackoffFactor), config.MaxBackoff)
	}

	return nil // Sollte nie erreicht werden
}

// minDuration gibt das Minimum von zwei time.Duration zurück
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// **********************************************************************
// ProviderHealth - Status eines Providers für Health Checks
type ProviderHealth struct {
	Model          string                 `json:"model"`
	Status         string                 `json:"status"` // "available", "unavailable", "circuit_open"
	Latency        time.Duration          `json:"latency_ms"`
	LastChecked    time.Time              `json:"last_checked"`
	Error          string                 `json:"error,omitempty"`
	CircuitDetails map[string]interface{} `json:"circuit_details,omitempty"`
}

// ProbeProviderModelList prüft die Erreichbarkeit eines Providers über seinen
// kostenlosen Modell-Listen-Endpoint (GET /models). Im Gegensatz zu einem
// Chat-Completion-"ping" verursacht das KEINE Token-Kosten, da keine
// Inferenz läuft — es wird nur die Modellliste abgerufen.
//
// Status-Varianten:
//   - "available":    HTTP 200, Provider + Key funktionieren
//   - "auth_failed":  HTTP 401/403, Key ungültig (Provider aber erreichbar)
//   - "unavailable":  Netzwerkfehler, Timeout, sonstiger HTTP-Fehler
func ProbeProviderModelList(ctx context.Context, provider, apiKey string) ProviderHealth {
	start := time.Now()
	health := ProviderHealth{
		LastChecked: start,
	}

	endpoint, needsAuth := modelsEndpointForProvider(provider)
	if endpoint == "" {
		health.Status = "unavailable"
		health.Error = "no models endpoint known for provider: " + provider
		return health
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		health.Status = "unavailable"
		health.Error = err.Error()
		return health
	}
	if needsAuth && apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := defaultHTTPClient.Do(req)
	health.Latency = time.Since(start)
	if err != nil {
		health.Status = "unavailable"
		health.Error = err.Error()
		return health
	}
	defer resp.Body.Close()
	// Body verwerfen (limitiert, kein Voll-Parsen nötig)
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode == http.StatusOK:
		health.Status = "available"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		health.Status = "auth_failed"
		health.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	default:
		health.Status = "unavailable"
		health.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return health
}

// modelsEndpointForProvider liefert den GET /models-Endpoint eines Providers
// und ob dieser Bearer-Auth benötigt. Mammouth ist key-less.
func modelsEndpointForProvider(provider string) (string, bool) {
	switch provider {
	case "mammouth":
		return mammouthModelsEndpoint, false
	case "moonshot":
		return moonshotModelsEndpoint, true
	case "zai":
		return zaiModelsEndpoint, true
	case "longcat":
		return longcatModelsEndpoint, true
	case "cheaperinference":
		return cheaperinferenceModelsEndpoint, true
	case "openrouter":
		return openrouterModelsEndpoint, true
	default:
		return "", false
	}
}

// **********************************************************************
// isContextLimitError prüft ob der Fehler ein Context-Limit-Überschreitung ist
func isContextLimitError(errText string) bool {
	lower := strings.ToLower(errText)
	contextKeywords := []string{
		"context length exceeded",
		"context window exceeded",
		"maximum context length",
		"token limit exceeded",
		"too many tokens",
		"context limit",
		"maximum token",
	}
	for _, kw := range contextKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// defaultHTTPClient wird für Provider-Pings wiederverwendet (Connection-Pooling).
var defaultHTTPClient = &http.Client{}

// chatHTTPClient wird von CallAPI/CallAPIStream genutzt. Eigener Client, weil
// nur Chat-Calls (nicht Pings) ins Kommunikationsprotokoll gehören; ohne
// aktiven Logger reicht der Transport unverändert durch.
var chatHTTPClient = &http.Client{Transport: NewCommLogTransport(nil)}

// **********************************************************************
// CallAPI führt einen HTTP-Call zu einem AI-Provider durch
func CallAPI(ctx context.Context, cfg *ProviderConfig, request map[string]interface{},
	timeoutSec int) (string, *UsageData, string, []ToolCall, error) {

	start := time.Now()
	logF := map[string]interface{}{"endpoint": cfg.Endpoint, "model": cfg.Model}

	LogDebug("Making API request", logF)

	if timeoutSec > 0 {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
			defer cancel()
		}
	}

	jsonData, _ := json.Marshal(request)

	req, err := http.NewRequestWithContext(ctx, "POST", cfg.Endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		LogError("Failed to create request", err, logF)
		return "", nil, "", nil, NewError(ErrAPIFailed, "Failed to create HTTP request", err, logF)
	}

	req.Header.Set("Content-Type", "application/json")
	if cfg.Type == "anthropic" {
		req.Header.Set("x-api-key", cfg.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}

	resp, err := chatHTTPClient.Do(req)
	if err != nil {
		LogError("HTTP request failed", err, logF)
		return "", nil, "", nil, NewError(ErrAPIFailed, "HTTP request failed", err, logF)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		logF["status_code"] = resp.StatusCode
		logF["body"] = string(body)
		LogError("HTTP error", nil, logF)

		var retryAfter time.Duration
		if retryHeader := resp.Header.Get("Retry-After"); retryHeader != "" {
			if seconds, err := strconv.Atoi(retryHeader); err == nil {
				retryAfter = time.Duration(seconds) * time.Second
			}
		}

		apiErr := classifyHTTPError(resp.StatusCode, string(body), nil)
		apiErr.RetryAfter = retryAfter
		return "", nil, "", nil, apiErr
	}

	body, _ := io.ReadAll(resp.Body)
	LogDebug("API response", map[string]interface{}{
		"size_bytes":  len(body),
		"duration_ms": time.Since(start).Milliseconds(),
	})

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		LogError("Failed to parse response", err, logF)
		return "", nil, "", nil, NewError(ErrAPIFailed, "Failed to parse JSON response", err, logF)
	}

	if errMsg, ok := result["error"].(map[string]interface{}); ok {
		errText := fmt.Sprintf("%v", errMsg["message"])
		LogError("API error in response", nil, map[string]interface{}{"api_error": errText})

		if isContextLimitError(errText) {
			return "", nil, "", nil, &APIError{
				Type:       ErrClientError,
				StatusCode: 400,
				Message:    errText,
			}
		}

		return "", nil, "", nil, NewError(ErrAPIFailed, errText, nil, logF)
	}

	usage := ExtractUsage(result, cfg.Type)
	toolCalls := extractToolCalls(result, cfg.Type)

	finishReason := ""
	if choices, ok := result["choices"].([]interface{}); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]interface{}); ok {
			if fr, ok := choice["finish_reason"].(string); ok {
				finishReason = fr
			}
		}
	}
	if finishReason == "" && cfg.Type == "anthropic" {
		if sr, ok := result["stop_reason"].(string); ok {
			finishReason = sr
		}
	}

	// Anthropic-Format: content[] kann mehrere text-Blocks und/oder tool_use-
	// Blocks enthalten (z.B. "Ich schaue nach." + tool_use). Alle text-Blocks
	// werden verkettet; ein reiner Tool-Use-Response (kein text-Block) ist
	// gültig und liefert einen leeren String zurück, kein Fehler.
	if cfg.Type == "anthropic" {
		if content, ok := result["content"].([]interface{}); ok {
			var textParts []string
			for _, item := range content {
				block, ok := item.(map[string]interface{})
				if !ok || block["type"] != "text" {
					continue
				}
				if text, ok := block["text"].(string); ok {
					textParts = append(textParts, text)
				}
			}
			return strings.Join(textParts, ""), usage, finishReason, toolCalls, nil
		}
	}

	// OpenAI-Format: choices[0].message.content. content:null ist normal,
	// wenn stattdessen tool_calls gesetzt sind (Tool-Use-Response) — nur ohne
	// tool_calls ist eine leere Antwort ein echter Fehler (z.B. max_tokens zu
	// niedrig).
	if choices, ok := result["choices"].([]interface{}); ok && len(choices) > 0 {
		if msg, ok := choices[0].(map[string]interface{})["message"].(map[string]interface{}); ok {
			if content, ok := msg["content"].(string); ok {
				return content, usage, finishReason, toolCalls, nil
			}
			if msg["content"] == nil {
				if len(toolCalls) > 0 {
					return "", usage, finishReason, toolCalls, nil
				}
				return "", usage, finishReason, nil, NewError(ErrClientError,
					"leere Antwort: max_tokens zu niedrig oder Modell-Limit erreicht", nil, logF)
			}
		}
	}

	LogError("Unexpected response format", nil, logF)
	return "", nil, "", nil, NewError(ErrUnexpectedFormat, "Unexpected response format", nil, logF)
}

// **********************************************************************
// CallAPIStream führt einen Streaming-HTTP-Call zu einem OpenAI-kompatiblen
// Provider durch. Der zurückgegebene io.ReadCloser muss vom Aufrufer
// geschlossen werden. Timeout/Deadline kommen aus ctx.
func CallAPIStream(ctx context.Context, cfg *ProviderConfig, request map[string]interface{}) (io.ReadCloser, error) {
	logF := map[string]interface{}{"endpoint": cfg.Endpoint, "model": cfg.Model, "stream": true}
	LogDebug("Making streaming API request", logF)

	request["stream"] = true
	// OpenAI-kompatible Provider schicken den usage-Chunk im Stream nur auf
	// Anfrage. Ohne ihn bleibt dem Aufrufer nur EstimateUsage (ohne
	// Cache-Rabatt, grob überschätzt) — Kosten-Tracking und Budget-Hard-Stop
	// lagen dadurch für Claude Code über die Bridge ~4x zu hoch. Ein vom
	// Client gesetztes stream_options bleibt unangetastet.
	if cfg.Type != "anthropic" {
		if _, ok := request["stream_options"]; !ok {
			request["stream_options"] = map[string]interface{}{"include_usage": true}
		}
	}

	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, NewError(ErrAPIFailed, "Failed to marshal request", err, logF)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", cfg.Endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, NewError(ErrAPIFailed, "Failed to create HTTP request", err, logF)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cfg.Type == "anthropic" {
		req.Header.Set("x-api-key", cfg.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}

	resp, err := chatHTTPClient.Do(req)
	if err != nil {
		return nil, NewError(ErrAPIFailed, "HTTP request failed", err, logF)
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		logF["status_code"] = resp.StatusCode
		logF["body"] = string(body)
		LogError("HTTP error", nil, logF)
		apiErr := classifyHTTPError(resp.StatusCode, string(body), nil)
		return nil, apiErr
	}

	return resp.Body, nil
}

// ExtractUsage liest Token-Verbrauch aus Provider-Response
func ExtractUsage(result map[string]interface{}, providerType string) *UsageData {
	u, ok := result["usage"].(map[string]interface{})
	if !ok {
		return nil
	}
	usage := &UsageData{}
	toInt := func(v interface{}) int {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
		return 0
	}

	// Versuche provider-spezifische Feldnamen
	if providerType == "anthropic" {
		usage.InputTokens = toInt(u["input_tokens"])
		usage.OutputTokens = toInt(u["output_tokens"])
	} else {
		usage.InputTokens = toInt(u["prompt_tokens"])
		usage.OutputTokens = toInt(u["completion_tokens"])
	}

	// Fallback fur Gemini-Format
	if usage.InputTokens == 0 {
		usage.InputTokens = toInt(u["promptTokenCount"])
	}
	if usage.OutputTokens == 0 {
		usage.OutputTokens = toInt(u["candidatesTokenCount"])
	}

	// Cache-/Reasoning-Details: OpenAI-kompatibel (prompt_tokens_details /
	// completion_tokens_details), Anthropic liefert cache_read_input_tokens.
	if d, ok := u["prompt_tokens_details"].(map[string]interface{}); ok {
		usage.CachedTokens = toInt(d["cached_tokens"])
	}
	if usage.CachedTokens == 0 {
		usage.CachedTokens = toInt(u["cache_read_input_tokens"])
	}
	if d, ok := u["completion_tokens_details"].(map[string]interface{}); ok {
		usage.ReasoningTokens = toInt(d["reasoning_tokens"])
	}

	// Wenn Input/Output immer noch 0, versuche total_tokens direkt
	if usage.InputTokens == 0 && usage.OutputTokens == 0 {
		usage.TotalTokens = toInt(u["total_tokens"])
	} else {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}

	return usage
}

// extractToolCalls liest Tool-Calls aus einer Provider-Response.
// OpenAI-Format: choices[0].message.tool_calls (Array von {id, type, function:{name, arguments}}).
// Anthropic-Format: content[] enthält Blocks mit type=="tool_use" ({id, name, input}).
// Liefert nil wenn keine Tool-Calls vorhanden sind.
func extractToolCalls(result map[string]interface{}, providerType string) []ToolCall {
	if providerType == "anthropic" {
		content, ok := result["content"].([]interface{})
		if !ok {
			return nil
		}
		var calls []ToolCall
		for _, item := range content {
			block, ok := item.(map[string]interface{})
			if !ok || block["type"] != "tool_use" {
				continue
			}
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			argsJSON := "{}"
			if input, ok := block["input"]; ok {
				if b, err := json.Marshal(input); err == nil {
					argsJSON = string(b)
				}
			}
			calls = append(calls, ToolCall{
				ID:       id,
				Type:     "function",
				Function: ToolCallFunction{Name: name, Arguments: argsJSON},
			})
		}
		return calls
	}

	choices, ok := result["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return nil
	}
	choice, ok := choices[0].(map[string]interface{})
	if !ok {
		return nil
	}
	msg, ok := choice["message"].(map[string]interface{})
	if !ok {
		return nil
	}
	rawCalls, ok := msg["tool_calls"].([]interface{})
	if !ok {
		return nil
	}
	var calls []ToolCall
	for _, item := range rawCalls {
		tc, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := tc["id"].(string)
		tcType, _ := tc["type"].(string)
		if tcType == "" {
			tcType = "function"
		}
		fn, _ := tc["function"].(map[string]interface{})
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		calls = append(calls, ToolCall{
			ID:       id,
			Type:     tcType,
			Function: ToolCallFunction{Name: name, Arguments: args},
		})
	}
	return calls
}

// EstimateUsage schatzt Token-Verbrauch heuristisch
// Konservative Naherung: 3 Zeichen ~ 1 Token (westliche Sprachen)
func EstimateUsage(inputText, outputText string) *UsageData {
	inputTokens := len([]rune(inputText)) / 3
	if inputTokens < 1 {
		inputTokens = 1
	}
	outputTokens := len([]rune(outputText)) / 3
	if outputTokens < 1 {
		outputTokens = 1
	}
	return &UsageData{
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		TotalTokens:  inputTokens + outputTokens,
	}
}
