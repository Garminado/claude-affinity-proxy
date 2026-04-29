package main

import (
	"strings"
	"testing"
)

var allOn = TriggerConfig{OnThinking: true, OnTool: true, OnCache: true}

// turn1：会话第一轮，仅有用户首条消息。
const turn1 = `{
  "model": "claude-sonnet-4-6",
  "max_tokens": 1024,
  "system": "You are a helpful weather assistant.",
  "tools": [
    {"name": "get_weather", "description": "Get weather", "input_schema": {"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}},
    {"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}
  ],
  "thinking": {"type": "enabled", "budget_tokens": 4096},
  "messages": [
    {"role": "user", "content": "What is the weather in Paris and the local time?"}
  ]
}`

// turn2：第二轮，assistant 已经产出 thinking + tool_use，user 回了 tool_result。
const turn2 = `{
  "model": "claude-sonnet-4-6",
  "max_tokens": 1024,
  "system": "You are a helpful weather assistant.",
  "tools": [
    {"name": "get_weather", "description": "Get weather", "input_schema": {"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}},
    {"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}
  ],
  "thinking": {"type": "enabled", "budget_tokens": 4096},
  "messages": [
    {"role": "user", "content": "What is the weather in Paris and the local time?"},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "I need to call get_weather first.", "signature": "WaUjzkypQ2mUEVM36O2TxuC06KN8xyfbJwyem2dw3URve"},
      {"type": "tool_use", "id": "toolu_01abc", "name": "get_weather", "input": {"location": "Paris"}}
    ]},
    {"role": "user", "content": [
      {"type": "tool_result", "tool_use_id": "toolu_01abc", "content": "20C, sunny"}
    ]}
  ]
}`

// turn3：在 turn2 之上又发生了一轮工具调用循环。
const turn3 = `{
  "model": "claude-sonnet-4-6",
  "max_tokens": 1024,
  "system": "You are a helpful weather assistant.",
  "tools": [
    {"name": "get_weather", "description": "Get weather", "input_schema": {"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}},
    {"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}
  ],
  "thinking": {"type": "enabled", "budget_tokens": 4096},
  "messages": [
    {"role": "user", "content": "What is the weather in Paris and the local time?"},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "I need to call get_weather first.", "signature": "WaUjzkypQ2mUEVM36O2TxuC06KN8xyfbJwyem2dw3URve"},
      {"type": "tool_use", "id": "toolu_01abc", "name": "get_weather", "input": {"location": "Paris"}}
    ]},
    {"role": "user", "content": [
      {"type": "tool_result", "tool_use_id": "toolu_01abc", "content": "20C, sunny"}
    ]},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "Now the time.", "signature": "EosnCkYICxIMMb3LzNrMu"},
      {"type": "tool_use", "id": "toolu_02def", "name": "get_time", "input": {"tz": "Europe/Paris"}}
    ]},
    {"role": "user", "content": [
      {"type": "tool_result", "tool_use_id": "toolu_02def", "content": "14:30"}
    ]}
  ]
}`

// 同会话连续三轮的 hash 必须完全一致——这是亲和的核心正确性保证。
func TestAffinityStableAcrossTurns(t *testing.T) {
	r1 := Inspect([]byte(turn1), allOn)
	r2 := Inspect([]byte(turn2), allOn)
	r3 := Inspect([]byte(turn3), allOn)

	if r1.AffinityKey == "" || r2.AffinityKey == "" || r3.AffinityKey == "" {
		t.Fatalf("expected non-empty keys, got %q %q %q", r1.AffinityKey, r2.AffinityKey, r3.AffinityKey)
	}
	if r1.AffinityKey != r2.AffinityKey || r2.AffinityKey != r3.AffinityKey {
		t.Fatalf("keys differ across turns:\n  t1=%s\n  t2=%s\n  t3=%s", r1.AffinityKey, r2.AffinityKey, r3.AffinityKey)
	}
	for i, r := range []InspectResult{r1, r2, r3} {
		if r.Tier != TierStrict {
			t.Fatalf("turn%d: tier = %q, want strict", i+1, r.Tier)
		}
	}
}

// 触发条件矩阵测试：覆盖 strict / loose / none 各分支。
func TestTriggerDetection(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		trig     TriggerConfig
		wantKey  bool
		wantTier AffinityTier
		wantTrig []string
	}{
		{
			name:     "plain chat is ignored",
			body:     `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`,
			trig:     allOn,
			wantKey:  false,
			wantTier: TierNone,
			wantTrig: nil,
		},
		{
			name:     "top-level thinking enabled is strict",
			body:     `{"model":"m","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"q"}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierStrict,
			wantTrig: []string{TriggerThinking},
		},
		{
			name:     "thinking disabled does not trigger",
			body:     `{"model":"m","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"q"}]}`,
			trig:     allOn,
			wantKey:  false,
			wantTier: TierNone,
			wantTrig: nil,
		},
		{
			name:     "tools array is strict (tool_use_id may follow)",
			body:     `{"model":"m","tools":[{"name":"a","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"q"}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierStrict,
			wantTrig: []string{TriggerTool},
		},
		{
			name:     "tool_result in messages is strict",
			body:     `{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"a","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"r"}]}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierStrict,
			wantTrig: []string{TriggerTool},
		},
		{
			name:     "cache_control on system block alone is loose",
			body:     `{"model":"m","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"q"}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierLoose,
			wantTrig: []string{TriggerCache},
		},
		{
			name:     "cache_control on tool is strict (tool wins over cache)",
			body:     `{"model":"m","tools":[{"name":"a","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"q"}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierStrict,
			wantTrig: []string{TriggerTool, TriggerCache},
		},
		{
			// 回归：messages 内 cache_control 必须判为 strict 而非 loose。
			// 否则在 system+tools 都为空时所有这类请求都会塌缩到一个渠道。
			name:     "cache_control inside message content is strict",
			body:     `{"model":"m","system":"sys","messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]}]}`,
			trig:     allOn,
			wantKey:  true,
			wantTier: TierStrict,
			wantTrig: []string{TriggerCache},
		},
		{
			name:     "thinking disabled by trigger config",
			body:     `{"model":"m","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"q"}]}`,
			trig:     TriggerConfig{OnThinking: false, OnTool: true, OnCache: true},
			wantKey:  false,
			wantTier: TierNone,
			wantTrig: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Inspect([]byte(tc.body), tc.trig)
			if (got.AffinityKey != "") != tc.wantKey {
				t.Fatalf("wantKey=%v got=%q (reason=%q)", tc.wantKey, got.AffinityKey, got.Reason)
			}
			if got.Tier != tc.wantTier {
				t.Fatalf("tier: want %q got %q", tc.wantTier, got.Tier)
			}
			if !equalStringSets(got.Triggers, tc.wantTrig) {
				t.Fatalf("triggers: want %v got %v", tc.wantTrig, got.Triggers)
			}
		})
	}
}

// 回归测试：多个用户请求共享同一 system + tools，应该塌缩到同一个 loose key，
// 让上游 cache 真正能跨用户复用。
func TestLooseSharesAcrossUsers(t *testing.T) {
	bodyFor := func(firstUser string) string {
		return `{
  "model": "claude-sonnet-4-6",
  "system": [{"type":"text","text":"BIG SHARED SYSTEM PROMPT","cache_control":{"type":"ephemeral"}}],
  "messages": [{"role":"user","content":"` + firstUser + `"}]
}`
	}
	a := Inspect([]byte(bodyFor("question A from user 1")), allOn)
	b := Inspect([]byte(bodyFor("totally different question from user 2")), allOn)
	c := Inspect([]byte(bodyFor("yet another prompt from user 3")), allOn)

	for i, r := range []InspectResult{a, b, c} {
		if r.Tier != TierLoose {
			t.Fatalf("body %d: tier=%q want loose", i, r.Tier)
		}
		if r.AffinityKey == "" {
			t.Fatalf("body %d: empty key", i)
		}
	}
	if a.AffinityKey != b.AffinityKey || b.AffinityKey != c.AffinityKey {
		t.Fatalf("loose keys must collapse:\n  a=%s\n  b=%s\n  c=%s", a.AffinityKey, b.AffinityKey, c.AffinityKey)
	}

	// 不同 system 必须算出不同的 loose key。
	other := Inspect([]byte(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"DIFFERENT SYSTEM","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"x"}]}`), allOn)
	if other.AffinityKey == a.AffinityKey {
		t.Fatal("different system should yield a different loose key")
	}
}

// 验证 strict 档下不同用户的 thinking / tool 会话不会塌缩到同一渠道——
// 否则后续轮次的 signature / tool_use_id 校验会失败。
func TestStrictDoesNotShareAcrossUsers(t *testing.T) {
	bodyFor := func(firstUser string) string {
		return `{
  "model": "claude-sonnet-4-6",
  "system": "shared system",
  "thinking": {"type":"enabled","budget_tokens":1024},
  "messages": [{"role":"user","content":"` + firstUser + `"}]
}`
	}
	a := Inspect([]byte(bodyFor("user 1 question")), allOn)
	b := Inspect([]byte(bodyFor("user 2 question")), allOn)

	if a.Tier != TierStrict || b.Tier != TierStrict {
		t.Fatalf("expected strict tier, got a=%q b=%q", a.Tier, b.Tier)
	}
	if a.AffinityKey == b.AffinityKey {
		t.Fatal("strict keys must differ when first-user differs")
	}
}

// 通过 hash 输入里的 tier 标签防止罕见碰撞：first_user 恰好为空的 strict
// 与同 model/system/tools 的 loose 必须算出不同 key。
func TestLooseAndStrictNeverCollide(t *testing.T) {
	loose := computeKey(TierLoose, "m", "sys", "tools", "")
	strictEmpty := computeKey(TierStrict, "m", "sys", "tools", "")
	if loose == strictEmpty {
		t.Fatal("loose and strict-with-empty-first-user must not collide")
	}
}

// 回归测试："所有流量塌缩到一个渠道" bug：当 messages 里有 cache_control，
// 且 system / tools 全空时，loose hash 会退化成常量。代理必须在这种情况
// 下要么走 strict（按 first_user 分散），要么直接不注入 header；总之
// 两个不同用户绝不能算出同一个非空 key。
func TestLooseGuardEmptyPrefix(t *testing.T) {
	bodyFor := func(firstUser string) string {
		return `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"` + firstUser + `","cache_control":{"type":"ephemeral"}}]}]}`
	}
	a := Inspect([]byte(bodyFor("user A")), allOn)
	b := Inspect([]byte(bodyFor("user B")), allOn)

	// 当前设计：messages 内 cache_control 走 strict，所以不同 first_user
	// 必须得到不同的 key，或者干脆都不注入 header；绝不能产生相同的非空 key。
	if a.AffinityKey != "" && a.AffinityKey == b.AffinityKey {
		t.Fatalf("two different users must not collapse onto the same key: %s", a.AffinityKey)
	}
}

// messages 内 cache_control 应判为 strict（按会话粒度路由）。
func TestMessagesCacheControlIsStrict(t *testing.T) {
	body := `{"model":"m","system":"sys","messages":[
		{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]}
	]}`
	r := Inspect([]byte(body), allOn)
	if r.Tier != TierStrict {
		t.Fatalf("tier=%q want strict", r.Tier)
	}
	if r.AffinityKey == "" {
		t.Fatalf("expected non-empty key, got empty (reason=%q)", r.Reason)
	}
}

// 当 system 上挂 cache_control（合法的多用户 cache 共享场景），loose 路径
// 应该正常工作。
func TestLooseSafeWhenSystemNonEmpty(t *testing.T) {
	body := `{"model":"m","system":[{"type":"text","text":"shared","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"x"}]}`
	r := Inspect([]byte(body), allOn)
	if r.Tier != TierLoose || r.AffinityKey == "" {
		t.Fatalf("want non-empty loose key, got tier=%q key=%q reason=%q", r.Tier, r.AffinityKey, r.Reason)
	}
}

// metadata.user_id 存在时应短路所有亲和判断，让上游按 user_id 自行路由。
func TestMetadataUserIDSkips(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "with thinking",
			body: `{"model":"m","metadata":{"user_id":"u-123"},"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"q"}]}`,
		},
		{
			name: "with tools",
			body: `{"model":"m","metadata":{"user_id":"u-123"},"tools":[{"name":"a","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"q"}]}`,
		},
		{
			name: "with system cache_control",
			body: `{"model":"m","metadata":{"user_id":"u-123"},"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"q"}]}`,
		},
		{
			name: "empty user_id string still counts",
			body: `{"model":"m","metadata":{"user_id":""},"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"q"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Inspect([]byte(tc.body), allOn)
			if r.AffinityKey != "" {
				t.Fatalf("expected empty key, got %q", r.AffinityKey)
			}
			if r.Tier != TierNone {
				t.Fatalf("expected tier=none, got %q", r.Tier)
			}
			if r.Reason != "metadata_user_id" {
				t.Fatalf("expected reason=metadata_user_id, got %q", r.Reason)
			}
			if len(r.Triggers) != 0 {
				t.Fatalf("expected no triggers reported, got %v", r.Triggers)
			}
		})
	}
}

// 短路只对 metadata.user_id 生效，其它 metadata 字段不影响正常处理。
func TestMetadataWithoutUserIDStillProcesses(t *testing.T) {
	body := `{"model":"m","metadata":{"some_other":"x"},"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"q"}]}`
	r := Inspect([]byte(body), allOn)
	if r.Tier != TierStrict || r.AffinityKey == "" {
		t.Fatalf("want strict key, got tier=%q key=%q reason=%q", r.Tier, r.AffinityKey, r.Reason)
	}
}

// 改 model / system / first_user / 增减 tools 都必须改变 strict key。
func TestKeyChangesWhenIdentityChanges(t *testing.T) {
	base := turn1
	baseKey := Inspect([]byte(base), allOn).AffinityKey
	if baseKey == "" {
		t.Fatal("base key empty")
	}

	// 改 model -> key 必变。
	if k := Inspect([]byte(strings.Replace(base, `"claude-sonnet-4-6"`, `"claude-opus-4-6"`, 1)), allOn).AffinityKey; k == baseKey {
		t.Fatal("model change should change key")
	}
	// 改 system -> key 必变。
	if k := Inspect([]byte(strings.Replace(base, "helpful weather assistant", "evil weather assistant", 1)), allOn).AffinityKey; k == baseKey {
		t.Fatal("system change should change key")
	}
	// 改第一条 user 文本 -> key 必变。
	if k := Inspect([]byte(strings.Replace(base, "What is the weather in Paris and the local time?", "What is the weather in Tokyo?", 1)), allOn).AffinityKey; k == baseKey {
		t.Fatal("first-user change should change key")
	}
	// 增加一个新工具 -> key 必变。
	withMoreTools := strings.Replace(base, `{"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}`,
		`{"name": "get_time", "description": "Get time", "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}, {"name": "alarm", "description": "set alarm", "input_schema": {"type":"object"}}`, 1)
	if k := Inspect([]byte(withMoreTools), allOn).AffinityKey; k == baseKey {
		t.Fatal("adding a tool should change key")
	}
}

// tools 数组的次序变化不应改变 key（canonicalTools 会按 name 排序）。
func TestToolOrderInvariant(t *testing.T) {
	a := turn1
	// 交换两个工具的顺序。
	swapped := strings.Replace(a,
		`{"name": "get_weather", "description": "Get weather", "input_schema": {"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}},
    {"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}}`,
		`{"name": "get_time",    "description": "Get time",    "input_schema": {"type":"object","properties":{"tz":{"type":"string"}}}},
    {"name": "get_weather", "description": "Get weather", "input_schema": {"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}}`,
		1,
	)
	if Inspect([]byte(a), allOn).AffinityKey != Inspect([]byte(swapped), allOn).AffinityKey {
		t.Fatal("tool order should not change key")
	}
}

// strict 触发但首条 user 没有任何 text 块（image-only），降级为不注入 header。
func TestNoFirstUserText(t *testing.T) {
	body := `{"model":"m","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	r := Inspect([]byte(body), allOn)
	if r.AffinityKey != "" {
		t.Fatalf("expected empty key (no first-user text), got %q", r.AffinityKey)
	}
	if r.Reason != "no_first_user_text" {
		t.Fatalf("expected reason=no_first_user_text, got %q", r.Reason)
	}
	if len(r.Triggers) == 0 {
		t.Fatal("expected triggers to still be reported")
	}
}

// 非法 JSON 直接降级为 reason=invalid_json，不注入 header。
func TestInvalidJSON(t *testing.T) {
	r := Inspect([]byte(`{not json`), allOn)
	if r.AffinityKey != "" || r.Reason != "invalid_json" {
		t.Fatalf("want invalid_json, got %+v", r)
	}
}

// system 字段 string 与 [TextBlock] 两种形式应规约成同样的纯文本。
func TestSystemAsTextArray(t *testing.T) {
	stringSys := `{"model":"m","system":"hello","tools":[{"name":"t","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"q"}]}`
	arraySys := `{"model":"m","system":[{"type":"text","text":"hello"}],"tools":[{"name":"t","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"q"}]}`
	a := Inspect([]byte(stringSys), allOn).AffinityKey
	b := Inspect([]byte(arraySys), allOn).AffinityKey
	if a == "" || b == "" {
		t.Fatalf("empty keys: a=%q b=%q", a, b)
	}
	if a != b {
		t.Fatalf("string vs array system text should match: %s vs %s", a, b)
	}
}

// 比较两个字符串切片是否构成相同的多重集（顺序无关）。
func equalStringSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, s := range a {
		m[s]++
	}
	for _, s := range b {
		m[s]--
	}
	for _, v := range m {
		if v != 0 {
			return false
		}
	}
	return true
}

// 性能基准：典型多轮 body 上 Inspect 的耗时与分配。
func BenchmarkInspect(b *testing.B) {
	body := []byte(turn3)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for i := 0; i < b.N; i++ {
		_ = Inspect(body, allOn)
	}
}
