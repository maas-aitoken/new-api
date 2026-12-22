// Command autosim exercises the auto router end to end without real traffic:
// a mock upstream with per-model latency and failures, a seeded test
// database whose channels point at it, and a load generator that replays
// Claude Code style agent sessions.
//
//	go run ./pkg/autorouter/autosim mock -listen 127.0.0.1:18080 [-config sim.json]
//	go run ./pkg/autorouter/autosim seed -db /tmp/autosim/one-api.db -mock http://127.0.0.1:18080 [-config sim.json]
//	go run ./pkg/autorouter/autosim load -base http://127.0.0.1:3300 -key sk-... -mock http://127.0.0.1:18080
//
// The mock serves OpenAI chat completions, Gemini streamGenerateContent and a
// jev decisions endpoint (/jev). Profiles change at runtime:
//
//	curl -X POST 127.0.0.1:18080/_sim/models/gemini-4-carbon -d '{"ttft_ms":8000}'
//	curl 127.0.0.1:18080/_sim/stats
//	curl -X POST 127.0.0.1:18080/_sim/reset
//
// The load generator tags every instruction with [sim-session=...], so the
// mock attributes each upstream attempt to its session without relying on
// metadata the conversion may drop. [task=...] and [difficulty=1..4] in an
// instruction steer the fake jev.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
)

// profile is how the mock behaves for one model. Durations are milliseconds
// from the moment the upstream request arrives.
type profile struct {
	// Type is "openai" or "gemini"; seed creates a channel of that type.
	Type string `json:"type"`
	// Ratio is the model ratio seed writes, so auto can compare prices.
	Ratio float64 `json:"ratio"`
	// TTFTMs is when the first visible answer token is sent.
	TTFTMs int `json:"ttft_ms"`
	// ThoughtFirstMs is when the first streamed thought is sent, if thoughts
	// stream at all: Gemini only streams them when the request sets
	// includeThoughts, OpenAI-style models when StreamReasoning is true.
	ThoughtFirstMs  int  `json:"thought_first_ms"`
	StreamReasoning bool `json:"stream_reasoning"`
	// Jitter scales every delay by a uniform factor in [1-Jitter, 1+Jitter].
	Jitter float64 `json:"jitter"`
	// FailRate is the probability of answering FailStatus before any output.
	FailRate   float64 `json:"fail_rate"`
	FailStatus int     `json:"fail_status"`
	// Tokens answer tokens are sent TokenIntervalMs apart after TTFTMs.
	Tokens          int `json:"tokens"`
	TokenIntervalMs int `json:"token_interval_ms"`
}

type jevProfile struct {
	TaskType    string  `json:"task_type"`
	Difficulty  int     `json:"difficulty"` // 1..4
	TaskChange  float64 `json:"task_change"`
	Benefit     float64 `json:"larger_model_benefit"`
	LatencyMs   int     `json:"latency_ms"`
	DisableJev  bool    `json:"disable"`
	FailureRate float64 `json:"failure_rate"`
}

type config struct {
	Models map[string]*profile `json:"models"`
	Jev    jevProfile          `json:"jev"`
}

// defaultConfig uses models of the shipped code.build ranking whose scores
// are close, so latency can decide between them. Every model has the same
// price, so price does not mask the effect of TTFT.
func defaultConfig() *config {
	gemini := func(ttft int) *profile {
		return &profile{Type: "gemini", Ratio: 1, TTFTMs: ttft, ThoughtFirstMs: 300, Jitter: 0.2, FailStatus: 500, Tokens: 20, TokenIntervalMs: 20}
	}
	openai := func(ttft int) *profile {
		return &profile{Type: "openai", Ratio: 1, TTFTMs: ttft, ThoughtFirstMs: 300, StreamReasoning: true, Jitter: 0.2, FailStatus: 500, Tokens: 20, TokenIntervalMs: 20}
	}
	return &config{
		Models: map[string]*profile{
			"gemini-4-carbon":   gemini(3000),
			"gemini-4-argon":    gemini(2000),
			"gemini-4-hydrogen": gemini(1500),
			"gpt-6.1-sol":       openai(1500),
			"gpt-6.1-terra":     openai(1500),
			"claude-sonnet-5-5": openai(1200),
		},
		Jev: jevProfile{TaskType: "code.build", Difficulty: 2, TaskChange: 0.9, Benefit: 0.2, LatencyMs: 100},
	}
}

func loadConfig(path string) *config {
	if path == "" {
		return defaultConfig()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("read config: %v", err)
	}
	cfg := &config{}
	if err := common.Unmarshal(data, cfg); err != nil {
		log.Fatalf("parse config: %v", err)
	}
	if len(cfg.Models) == 0 {
		log.Fatal("config has no models")
	}
	return cfg
}

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: autosim mock|seed|load|config [flags]")
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "mock":
		runMock(args)
	case "seed":
		runSeed(args)
	case "load":
		runLoad(args)
	case "config":
		data, _ := common.Marshal(defaultConfig())
		fmt.Println(string(data))
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

// ---------------------------------------------------------------- mock

var (
	sessionTag    = regexp.MustCompile(`\[sim-session=([A-Za-z0-9_-]+)\]`)
	taskTag       = regexp.MustCompile(`\[task=([a-z]+\.[a-z]+|unknown)\]`)
	difficultyTag = regexp.MustCompile(`\[difficulty=([1-4])\]`)
	geminiPath    = regexp.MustCompile(`/models/([^/:]+):(streamGenerateContent|generateContent)`)
)

type attempt struct {
	At              string `json:"at"`
	Model           string `json:"model"`
	Status          int    `json:"status"`
	IncludeThoughts bool   `json:"include_thoughts,omitempty"`
	Effort          string `json:"effort,omitempty"`
	FirstByteMs     int    `json:"first_byte_ms"`
}

type modelStats struct {
	Requests        int            `json:"requests"`
	Failures        int            `json:"failures"`
	IncludeThoughts int            `json:"include_thoughts"`
	Efforts         map[string]int `json:"efforts"`
}

type mockServer struct {
	mu       sync.Mutex
	cfg      *config
	models   map[string]*modelStats
	sessions map[string][]attempt
	jevCalls int
}

func runMock(args []string) {
	fs := flag.NewFlagSet("mock", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:18080", "listen address")
	configPath := fs.String("config", "", "profile JSON (default: autosim config)")
	_ = fs.Parse(args)

	s := &mockServer{cfg: loadConfig(*configPath)}
	s.reset()
	mux := http.NewServeMux()
	mux.HandleFunc("/jev", s.handleJev)
	mux.HandleFunc("/v1/route", s.handleRoute)
	mux.HandleFunc("/v1/chat/completions", s.handleOpenAI)
	mux.HandleFunc("/_sim/stats", s.handleStats)
	mux.HandleFunc("/_sim/reset", func(w http.ResponseWriter, r *http.Request) {
		s.reset()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/_sim/models/", s.handleProfile)
	mux.HandleFunc("/_sim/jev", s.handleJevProfile)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if geminiPath.MatchString(r.URL.Path) {
			s.handleGemini(w, r)
			return
		}
		http.NotFound(w, r)
	})
	log.Printf("mock upstream listening on http://%s (models: %s)", *listen, strings.Join(sortedKeys(s.cfg.Models), ", "))
	log.Fatal(http.ListenAndServe(*listen, mux))
}

func (s *mockServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = map[string]*modelStats{}
	s.sessions = map[string][]attempt{}
	s.jevCalls = 0
}

func (s *mockServer) profileOf(name string) (profile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.cfg.Models[name]
	if !ok {
		return profile{}, false
	}
	return *p, true
}

func (s *mockServer) record(session string, a attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.models[a.Model]
	if stats == nil {
		stats = &modelStats{Efforts: map[string]int{}}
		s.models[a.Model] = stats
	}
	stats.Requests++
	if a.Status != http.StatusOK {
		stats.Failures++
	}
	if a.IncludeThoughts {
		stats.IncludeThoughts++
	}
	if a.Effort != "" {
		stats.Efforts[a.Effort]++
	}
	if session != "" {
		s.sessions[session] = append(s.sessions[session], a)
	}
}

func (s *mockServer) handleStats(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	body, _ := common.Marshal(map[string]any{"models": s.models, "sessions": s.sessions, "jev_calls": s.jevCalls})
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// handleProfile merges a partial profile into a model's profile, adding the
// model when it is new.
func (s *mockServer) handleProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/_sim/models/")
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.cfg.Models[name]
	if r.Method == http.MethodPost {
		if current == nil {
			current = &profile{Type: "openai", Ratio: 1, FailStatus: 500, Tokens: 20, TokenIntervalMs: 20}
		}
		updated := *current
		if err := common.DecodeJson(r.Body, &updated); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.cfg.Models[name] = &updated
		current = &updated
		log.Printf("profile %s: %+v", name, updated)
	}
	if current == nil {
		http.NotFound(w, r)
		return
	}
	body, _ := common.Marshal(current)
	_, _ = w.Write(body)
}

func (s *mockServer) handleJevProfile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPost {
		updated := s.cfg.Jev
		if err := common.DecodeJson(r.Body, &updated); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.cfg.Jev = updated
		log.Printf("jev profile: %+v", updated)
	}
	body, _ := common.Marshal(s.cfg.Jev)
	_, _ = w.Write(body)
}

// handleJev answers the router's classification with the configured
// decision, overridden by [task=...] and [difficulty=...] in the instruction.
func (s *mockServer) handleJev(w http.ResponseWriter, r *http.Request) {
	var request struct {
		State map[string]string `json:"state"`
	}
	if err := common.DecodeJson(r.Body, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	jev := s.cfg.Jev
	s.jevCalls++
	s.mu.Unlock()
	time.Sleep(time.Duration(jev.LatencyMs) * time.Millisecond)
	if jev.DisableJev || rand.Float64() < jev.FailureRate {
		http.Error(w, "jev disabled by autosim", http.StatusServiceUnavailable)
		return
	}
	current := request.State["current_task"]
	taskType, difficulty := jev.TaskType, jev.Difficulty
	if match := taskTag.FindStringSubmatch(current); match != nil {
		taskType = match[1]
	}
	if match := difficultyTag.FindStringSubmatch(current); match != nil {
		difficulty, _ = strconv.Atoi(match[1])
	}
	difficulty = min(max(difficulty, 1), 4)
	score := float64(difficulty - 1)
	answers := map[string]any{
		"task_type": map[string]any{
			"type": "choice", "choice": taskType, "confidence": 0.9,
			"probabilities": map[string]float64{taskType: 0.9},
		},
		"difficulty": map[string]any{
			"type": "score", "score": score,
			"probabilities": map[string]float64{strconv.Itoa(difficulty - 1): 0.9},
		},
		"task_change":          map[string]any{"type": "noul", "noul": jev.TaskChange},
		"larger_model_benefit": map[string]any{"type": "noul", "noul": jev.Benefit},
	}
	body, _ := common.Marshal(map[string]any{"model": "autosim-jev", "answers": answers})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// handleRoute implements the pluggable Protocol v2.2 POST /v1/route endpoint so
// autosim mock can act directly as a remote_http strategy without autorouterd.
func (s *mockServer) handleRoute(w http.ResponseWriter, r *http.Request) {
	var req autorouter.RouteRequest
	if err := common.DecodeJson(r.Body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	jev := s.cfg.Jev
	s.jevCalls++
	s.mu.Unlock()
	time.Sleep(time.Duration(jev.LatencyMs) * time.Millisecond)
	if jev.DisableJev || rand.Float64() < jev.FailureRate {
		http.Error(w, "strategy disabled by autosim", http.StatusServiceUnavailable)
		return
	}
	if len(req.Candidates) == 0 {
		http.Error(w, "no candidates", http.StatusBadRequest)
		return
	}

	candByModel := make(map[string]autorouter.CandidateRouteInfo, len(req.Candidates))
	ordered := make([]string, 0, len(req.Candidates))
	for _, c := range req.Candidates {
		candByModel[c.Model] = c
		ordered = append(ordered, c.Model)
	}
	slices.Sort(ordered)

	taskType, difficulty := jev.TaskType, jev.Difficulty
	if match := taskTag.FindStringSubmatch(req.Instruction.Text); match != nil {
		taskType = match[1]
	}
	if match := difficultyTag.FindStringSubmatch(req.Instruction.Text); match != nil {
		difficulty, _ = strconv.Atoi(match[1])
	}
	difficulty = min(max(difficulty, 1), 4)
	efforts := []string{"low", "medium", "high", "xhigh"}
	effort := efforts[difficulty-1]

	// Follow the previous session model on compaction or sub-agent continuation.
	prevModel := ""
	if req.SessionContext != nil && req.SessionContext.LastTurn != nil {
		prevModel = req.SessionContext.LastTurn.Model
	}
	keepPrev := prevModel != "" && (req.Instruction.IsCompaction || req.Instruction.Text == "" || jev.TaskChange < 0.5)

	var ranked []string
	if keepPrev {
		if _, ok := candByModel[prevModel]; ok {
			ranked = append(ranked, prevModel)
		}
	}
	for _, m := range ordered {
		if !slices.Contains(ranked, m) {
			ranked = append(ranked, m)
		}
	}

	decisions := make([]autorouter.DecisionItem, 0, min(len(ranked), 5))
	for i, m := range ranked {
		if i >= 5 {
			break
		}
		score := 1.0 - float64(i)*0.05
		reason := "autosim_ranked"
		if i == 0 && keepPrev && m == prevModel {
			reason = "inherit"
		}
		decisions = append(decisions, autorouter.DecisionItem{
			Model:      m,
			EffortMode: autorouter.EffortModeSet,
			Effort:     effort,
			Score:      &score,
			Reason:     reason,
		})
	}
	// Every answer is a classification, so the gateway may reuse it for the
	// rest of the instruction's turns.
	resp := autorouter.RouteResponse{
		Decisions: decisions,
		TaskType:  taskType,
		Reusable:  true,
	}
	body, _ := common.Marshal(resp)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// delay scales a profile duration by its jitter.
func (p profile) delay(ms int) time.Duration {
	factor := 1.0
	if p.Jitter > 0 {
		factor += (rand.Float64()*2 - 1) * p.Jitter
	}
	return time.Duration(float64(ms)*factor) * time.Millisecond
}

// fail answers a failure before any output when the profile says so.
func (s *mockServer) fail(w http.ResponseWriter, p profile, session string, a attempt) bool {
	if rand.Float64() >= p.FailRate {
		return false
	}
	status := p.FailStatus
	if status == 0 {
		status = http.StatusInternalServerError
	}
	a.Status = status
	s.record(session, a)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"message":"autosim injected failure","type":"upstream_error","code":%d}}`, status)
	return true
}

// streamer writes timed SSE events and reports when the first one left.
type streamer struct {
	w       http.ResponseWriter
	flusher http.Flusher
	start   time.Time
	first   time.Duration
}

func newStreamer(w http.ResponseWriter, start time.Time) *streamer {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	return &streamer{w: w, flusher: flusher, start: start}
}

func (s *streamer) waitUntil(offset time.Duration) {
	if wait := offset - time.Since(s.start); wait > 0 {
		time.Sleep(wait)
	}
}

func (s *streamer) send(payload any) {
	body, _ := common.Marshal(payload)
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", body)
	if s.first == 0 {
		s.first = time.Since(s.start)
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *mockServer) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, _ := io.ReadAll(r.Body)
	var request struct {
		Model           string `json:"model"`
		Stream          bool   `json:"stream"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := common.Unmarshal(body, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	session := sessionOf(body)
	p, ok := s.profileOf(request.Model)
	if !ok {
		http.Error(w, `{"error":{"message":"unknown model"}}`, http.StatusNotFound)
		return
	}
	a := attempt{At: start.Format("15:04:05.000"), Model: request.Model, Status: http.StatusOK, Effort: request.ReasoningEffort}
	if s.fail(w, p, session, a) {
		return
	}
	id := "chatcmpl-autosim-" + strconv.FormatInt(start.UnixNano(), 36)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": start.Unix(), "model": request.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	usage := map[string]any{"prompt_tokens": len(body) / 4, "completion_tokens": p.Tokens, "total_tokens": len(body)/4 + p.Tokens}
	if !request.Stream {
		time.Sleep(p.delay(p.TTFTMs))
		a.FirstByteMs = int(time.Since(start).Milliseconds())
		s.record(session, a)
		reply, _ := common.Marshal(map[string]any{"id": id, "object": "chat.completion", "created": start.Unix(), "model": request.Model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": answerText(request.Model, p.Tokens)}, "finish_reason": "stop"}},
			"usage":   usage})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
		return
	}
	out := newStreamer(w, start)
	ttft := p.delay(p.TTFTMs)
	if p.StreamReasoning && p.ThoughtFirstMs < p.TTFTMs {
		out.waitUntil(p.delay(p.ThoughtFirstMs))
		out.send(chunk(map[string]any{"role": "assistant", "reasoning_content": "thinking..."}, nil))
	}
	out.waitUntil(ttft)
	for i := range max(p.Tokens, 1) {
		out.send(chunk(map[string]any{"content": "tok" + strconv.Itoa(i) + " "}, nil))
		time.Sleep(time.Duration(p.TokenIntervalMs) * time.Millisecond)
	}
	out.send(chunk(map[string]any{}, "stop"))
	out.send(map[string]any{"id": id, "object": "chat.completion.chunk", "created": start.Unix(), "model": request.Model, "choices": []any{}, "usage": usage})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	a.FirstByteMs = int(out.first.Milliseconds())
	s.record(session, a)
}

func (s *mockServer) handleGemini(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	match := geminiPath.FindStringSubmatch(r.URL.Path)
	modelName, stream := match[1], match[2] == "streamGenerateContent"
	body, _ := io.ReadAll(r.Body)
	var request struct {
		GenerationConfig struct {
			ThinkingConfig *struct {
				IncludeThoughts *bool  `json:"includeThoughts"`
				ThinkingLevel   string `json:"thinkingLevel"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
	}
	if err := common.Unmarshal(body, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	session := sessionOf(body)
	p, ok := s.profileOf(modelName)
	if !ok {
		http.Error(w, `{"error":{"message":"unknown model"}}`, http.StatusNotFound)
		return
	}
	a := attempt{At: start.Format("15:04:05.000"), Model: modelName, Status: http.StatusOK}
	if config := request.GenerationConfig.ThinkingConfig; config != nil {
		a.IncludeThoughts = config.IncludeThoughts != nil && *config.IncludeThoughts
		a.Effort = config.ThinkingLevel
	}
	if s.fail(w, p, session, a) {
		return
	}
	candidate := func(parts []any, finish string) map[string]any {
		c := map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "index": 0}
		if finish != "" {
			c["finishReason"] = finish
		}
		return c
	}
	usage := map[string]any{"promptTokenCount": len(body) / 4, "candidatesTokenCount": p.Tokens, "totalTokenCount": len(body)/4 + p.Tokens}
	if !stream {
		time.Sleep(p.delay(p.TTFTMs))
		a.FirstByteMs = int(time.Since(start).Milliseconds())
		s.record(session, a)
		reply, _ := common.Marshal(map[string]any{"candidates": []any{candidate([]any{map[string]any{"text": answerText(modelName, p.Tokens)}}, "STOP")}, "usageMetadata": usage, "modelVersion": modelName})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
		return
	}
	out := newStreamer(w, start)
	ttft := p.delay(p.TTFTMs)
	// Gemini thinks before answering either way; only includeThoughts makes
	// the thinking visible early, which is the latency the fix recovers.
	if a.IncludeThoughts && p.ThoughtFirstMs < p.TTFTMs {
		out.waitUntil(p.delay(p.ThoughtFirstMs))
		out.send(map[string]any{"candidates": []any{candidate([]any{map[string]any{"text": "thinking...", "thought": true}}, "")}, "modelVersion": modelName})
	}
	out.waitUntil(ttft)
	for i := range max(p.Tokens, 1) {
		out.send(map[string]any{"candidates": []any{candidate([]any{map[string]any{"text": "tok" + strconv.Itoa(i) + " "}}, "")}, "modelVersion": modelName})
		time.Sleep(time.Duration(p.TokenIntervalMs) * time.Millisecond)
	}
	out.send(map[string]any{"candidates": []any{candidate([]any{map[string]any{"text": ""}}, "STOP")}, "usageMetadata": usage, "modelVersion": modelName})
	a.FirstByteMs = int(out.first.Milliseconds())
	s.record(session, a)
}

func sessionOf(body []byte) string {
	if match := sessionTag.FindSubmatch(body); match != nil {
		return string(match[1])
	}
	return ""
}

func answerText(modelName string, tokens int) string {
	return strings.TrimSpace(strings.Repeat("ok ", max(tokens, 1))) + " (" + modelName + ")"
}

// ---------------------------------------------------------------- seed

func runSeed(args []string) {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	dbPath := fs.String("db", "/tmp/autosim/one-api.db", "SQLite file to create; must not exist")
	mockURL := fs.String("mock", "http://127.0.0.1:18080", "mock upstream base URL")
	strategyURL := fs.String("strategy", "", "pluggable strategy base URL (defaults to -mock, using its /v1/route endpoint)")
	configPath := fs.String("config", "", "profile JSON (default: autosim config)")
	retryTimes := fs.Int("retry-times", 3, "RetryTimes option")
	_ = fs.Parse(args)
	cfg := loadConfig(*configPath)
	resolvedStrategyURL := strings.TrimRight(strings.TrimSpace(*strategyURL), "/")
	if resolvedStrategyURL == "" {
		resolvedStrategyURL = strings.TrimRight(strings.TrimSpace(*mockURL), "/")
	}

	if _, err := os.Stat(*dbPath); err == nil {
		log.Fatalf("%s already exists; seed only creates a fresh database", *dbPath)
	}
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		log.Fatal(err)
	}
	// Only the primary SQLite database is used, whatever the shell exports.
	for _, name := range []string{"SQL_DSN", "LOG_SQL_DSN", "REDIS_CONN_STRING"} {
		_ = os.Unsetenv(name)
	}
	common.IsMasterNode = true
	common.SQLitePath = *dbPath + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	if err := model.InitDB(); err != nil {
		log.Fatalf("init database: %v", err)
	}

	password, err := common.Password2Hash("autosim-root")
	if err != nil {
		log.Fatal(err)
	}
	user := model.User{Username: "root", Password: password, Role: common.RoleRootUser, Status: common.UserStatusEnabled,
		DisplayName: "Root User", Quota: 1_000_000_000, Group: "default", AffCode: "autosim"}
	must(model.DB.Create(&user).Error)
	must(model.DB.Create(&model.Setup{Version: "autosim", InitializedAt: time.Now().Unix()}).Error)

	key, err := common.GenerateKey()
	must(err)
	token := model.Token{UserId: user.Id, Key: key, Status: common.TokenStatusEnabled, Name: "autosim",
		CreatedTime: time.Now().Unix(), ExpiredTime: -1, UnlimitedQuota: true,
		// hybrid takes "auto" and named models, so load can mix in direct traffic.
		RoutingMode: common.TokenRoutingModeHybrid, Scene: common.TokenSceneOffice, AllowUserQuotaQuery: true}
	must(model.DB.Create(&token).Error)

	ratios, completions := map[string]float64{}, map[string]float64{}
	priority, weight := int64(0), uint(1)
	for _, name := range sortedKeys(cfg.Models) {
		p := cfg.Models[name]
		channelType := 1 // OpenAI
		if p.Type == "gemini" {
			channelType = 24 // Gemini
		}
		channel := model.Channel{Type: channelType, Key: "autosim", Status: common.ChannelStatusEnabled, Name: "autosim-" + name,
			BaseURL: &[]string{*mockURL}[0], Models: name, Group: "default", Priority: &priority, Weight: &weight, CreatedTime: time.Now().Unix()}
		must(channel.Insert())
		ratios[name], completions[name] = p.Ratio, 1
		log.Printf("channel #%d %s (%s)", channel.Id, name, p.Type)
	}
	ratioJSON, _ := common.Marshal(ratios)
	completionJSON, _ := common.Marshal(completions)
	strategiesJSON, _ := common.Marshal([]autorouter_setting.StrategyConfig{{
		ID:        "autosim",
		Type:      autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:  resolvedStrategyURL + "/v1/route",
		TimeoutMs: 5000,
	}})
	trafficPolicyJSON, _ := common.Marshal(autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "autosim",
		FallbackStrategy: autorouter_setting.FallbackDisabled,
	})
	options := map[string]string{
		"autorouter_setting.enabled":         "true",
		"autorouter_setting.strategies":      string(strategiesJSON),
		"autorouter_setting.traffic_policy":  string(trafficPolicyJSON),
		"autorouter_setting.catalog_api_key": "autosim-catalog-token",
		"autorouter_setting.route_log_mode":  "on",
		"RetryTimes":                         strconv.Itoa(*retryTimes),
		"ModelRatio":                         string(ratioJSON),
		"CompletionRatio":                    string(completionJSON),
		// The test machine's own load must not reject simulated traffic.
		"performance_setting.monitor_enabled": "false",
	}
	for key, value := range options {
		must(model.DB.Save(&model.Option{Key: key, Value: value}).Error)
	}
	if sqlDB, err := model.DB.DB(); err == nil {
		_ = sqlDB.Close()
	}

	fmt.Printf("\nseeded %s\n  token: sk-%s\n  login: root / autosim-root\n\n", *dbPath, key)
	fmt.Printf("start the gateway from an empty directory so the repository .env is not loaded:\n")
	fmt.Printf("  cd %s && SQLITE_PATH=%s PORT=3300 MEMORY_CACHE_ENABLED=true NEW_API_OTEL_ENABLED=false <new-api binary> --log-dir ./logs\n",
		filepath.Dir(*dbPath), *dbPath)
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// ---------------------------------------------------------------- load

type loadOptions struct {
	base, key, mock string
	sessions        int
	loops           int
	stepsPerLoop    int
	concurrency     int
	task            string
	directModels    []string
	directEvery     int
	compactAt       int
	pause           time.Duration
}

type result struct {
	session   string
	requested string
	status    int
	ttft      time.Duration
	total     time.Duration
	err       string
}

func runLoad(args []string) {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	var o loadOptions
	fs.StringVar(&o.base, "base", "http://127.0.0.1:3300", "gateway base URL")
	fs.StringVar(&o.key, "key", "", "gateway token (sk-...)")
	fs.StringVar(&o.mock, "mock", "http://127.0.0.1:18080", "mock upstream base URL, for the per-session report; empty skips it")
	fs.IntVar(&o.sessions, "sessions", 6, "agent sessions")
	fs.IntVar(&o.loops, "instructions", 3, "human instructions per session")
	fs.IntVar(&o.stepsPerLoop, "steps", 5, "agent requests per instruction (tool loop length)")
	fs.IntVar(&o.concurrency, "concurrency", 3, "sessions running at once")
	fs.StringVar(&o.task, "task", "code.build", "task type tag for jev on human instructions; compaction and summary messages carry none, so the mock jev default classifies them")
	directModels := fs.String("direct-models", "", "comma-separated models also requested by name, in rotation, so each keeps live samples")
	fs.IntVar(&o.directEvery, "direct-every", 0, "every Nth request of a session names a model directly (needs -direct-models)")
	fs.IntVar(&o.compactAt, "compact-at", 0, "after this many instructions, send a Claude Code compaction request and continue from its summary")
	fs.DurationVar(&o.pause, "pause", 0, "pause between requests of one session")
	_ = fs.Parse(args)
	if *directModels != "" {
		o.directModels = strings.Split(*directModels, ",")
	}
	if o.key == "" {
		log.Fatal("-key is required")
	}
	if o.mock != "" {
		resp, err := http.Post(strings.TrimRight(o.mock, "/")+"/_sim/reset", "application/json", nil)
		if err != nil {
			log.Fatalf("reset mock stats: %v", err)
		}
		resp.Body.Close()
	}

	runID := strconv.FormatInt(time.Now().Unix()%100000, 36)
	results := make(chan result, 1024)
	var wg sync.WaitGroup
	slots := make(chan struct{}, max(o.concurrency, 1))
	started := time.Now()
	for i := range o.sessions {
		session := fmt.Sprintf("%s-s%d", runID, i+1)
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			runSession(o, session, results)
		})
	}
	go func() { wg.Wait(); close(results) }()

	var all []result
	for r := range results {
		all = append(all, r)
		mark := "ok"
		if r.status != http.StatusOK {
			mark = fmt.Sprintf("HTTP %d %s", r.status, r.err)
		}
		log.Printf("%-12s %-16s ttft=%6dms total=%6dms %s", r.session, r.requested, r.ttft.Milliseconds(), r.total.Milliseconds(), mark)
	}
	report(o, all, time.Since(started))
}

// runSession replays one Claude Code session: each human instruction is
// followed by a tool loop that resends the history with tool results, which
// is how agent clients look on the wire.
func runSession(o loadOptions, session string, results chan<- result) {
	sessionID := fmt.Sprintf("00000000-0000-4000-8000-%012x", rand.Int64N(1<<48))
	var messages []any
	sent := 0
	for loop := range o.loops {
		if o.compactAt > 0 && loop == o.compactAt {
			compaction := append(slices.Clone(messages), map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
				"text": "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n\nYour task is to create a detailed summary of the conversation so far."}}})
			results <- send(o, session, sessionID, "auto", compaction)
			messages = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
				"text": fmt.Sprintf("This session is being continued from a previous conversation that ran out of context. The summary below covers the earlier portion of the conversation.\n\nSummary: [sim-session=%s] earlier work.\n\nContinue the conversation from where it left off without asking the user any further questions.", session)}}}}
		}
		instruction := fmt.Sprintf("[sim-session=%s] instruction %d: fix the failing test in module %d and explain the change.", session, loop+1, loop+1)
		if o.task != "" {
			instruction += " [task=" + o.task + "]"
		}
		messages = append(messages, map[string]any{"role": "user", "content": instruction})
		for step := range o.stepsPerLoop {
			sent++
			if len(o.directModels) > 0 && o.directEvery > 0 && sent%o.directEvery == 0 {
				// Background traffic naming a model: it feeds that model's live
				// samples, like other users on a shared gateway, and carries its
				// own session tag so it stays out of this session's sequence.
				direct := o.directModels[(sent/o.directEvery)%len(o.directModels)]
				probe := []any{map[string]any{"role": "user", "content": fmt.Sprintf("[sim-session=direct] ping %s %d", session, sent)}}
				results <- send(o, "direct", "", direct, probe)
			}
			results <- send(o, session, sessionID, "auto", messages)
			toolID := fmt.Sprintf("toolu_%d_%d", loop, step)
			messages = append(messages,
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": toolID, "name": "Read", "input": map[string]any{"path": "main.go"}}}},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": "file contents " + strconv.Itoa(step)}}},
			)
			if o.pause > 0 {
				time.Sleep(o.pause)
			}
		}
		messages = append(messages, map[string]any{"role": "assistant", "content": "done"})
	}
}

func send(o loadOptions, session, sessionID, requested string, messages []any) result {
	payload := map[string]any{
		"model": requested, "max_tokens": 4096, "stream": true,
		"thinking":      map[string]string{"type": "adaptive", "display": "summarized"},
		"output_config": map[string]string{"effort": "high"},
		"tools":         []any{map[string]any{"name": "Read", "description": "Read a file", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]string{"type": "string"}}}}},
		"messages":      messages,
	}
	if sessionID != "" {
		userID, _ := common.Marshal(map[string]string{"device_id": "autosim", "session_id": sessionID})
		payload["metadata"] = map[string]string{"user_id": string(userID)}
	}
	body, _ := common.Marshal(payload)
	r := result{session: session, requested: requested}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.base, "/")+"/v1/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", o.key)
	req.Header.Set("anthropic-version", "2023-06-01")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.err = err.Error()
		return r
	}
	defer resp.Body.Close()
	r.status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		r.err = strings.TrimSpace(string(data))
		r.total = time.Since(start)
		return r
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if r.ttft == 0 && strings.HasPrefix(line, "data: ") && strings.Contains(line, `"content_block_delta"`) {
			r.ttft = time.Since(start)
		}
	}
	r.total = time.Since(start)
	return r
}

func report(o loadOptions, all []result, elapsed time.Duration) {
	var ttfts []time.Duration
	failed := 0
	for _, r := range all {
		if r.status != http.StatusOK {
			failed++
			continue
		}
		if r.requested == "auto" && r.ttft > 0 {
			ttfts = append(ttfts, r.ttft)
		}
	}
	slices.Sort(ttfts)
	pct := func(q float64) time.Duration {
		if len(ttfts) == 0 {
			return 0
		}
		return ttfts[min(int(q*float64(len(ttfts))), len(ttfts)-1)]
	}
	fmt.Printf("\n== client: %d requests in %s, %d failed; auto TTFT p50=%dms p90=%dms\n",
		len(all), elapsed.Round(time.Second), failed, pct(0.5).Milliseconds(), pct(0.9).Milliseconds())
	if o.mock == "" {
		return
	}
	resp, err := http.Get(strings.TrimRight(o.mock, "/") + "/_sim/stats")
	if err != nil {
		log.Printf("read mock stats: %v", err)
		return
	}
	defer resp.Body.Close()
	var stats struct {
		Models   map[string]modelStats `json:"models"`
		Sessions map[string][]attempt  `json:"sessions"`
		JevCalls int                   `json:"jev_calls"`
	}
	if err := common.DecodeJson(resp.Body, &stats); err != nil {
		log.Printf("decode mock stats: %v", err)
		return
	}
	fmt.Printf("\n== upstream attempts per model (jev calls: %d)\n", stats.JevCalls)
	fmt.Printf("%-20s %8s %8s %16s  %s\n", "model", "attempts", "failed", "includeThoughts", "efforts")
	for _, name := range sortedKeys(stats.Models) {
		m := stats.Models[name]
		fmt.Printf("%-20s %8d %8d %16d  %v\n", name, m.Requests, m.Failures, m.IncludeThoughts, m.Efforts)
	}
	fmt.Printf("\n== per session: upstream model sequence (xN = consecutive attempts, ! = failed attempt)\n")
	totalSwitches := 0
	for _, name := range sortedKeys(stats.Sessions) {
		if name == "direct" {
			continue
		}
		var parts []string
		switches := 0
		attempts := stats.Sessions[name]
		for i := 0; i < len(attempts); {
			j := i
			failures := 0
			for j < len(attempts) && attempts[j].Model == attempts[i].Model {
				if attempts[j].Status != http.StatusOK {
					failures++
				}
				j++
			}
			part := fmt.Sprintf("%sx%d", attempts[i].Model, j-i)
			if failures > 0 {
				part += strings.Repeat("!", failures)
			}
			parts = append(parts, part)
			if i > 0 {
				switches++
			}
			i = j
		}
		totalSwitches += switches
		fmt.Printf("%-12s switches=%-3d %s\n", name, switches, strings.Join(parts, " -> "))
	}
	fmt.Printf("\ntotal model switches across sessions: %d\n", totalSwitches)
}

// ---------------------------------------------------------------- helpers

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
