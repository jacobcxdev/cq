package antigravity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func pageServer(t *testing.T, tool Tool) string {
	t.Helper()
	config, stop, err := ServeTools(t.Context(), []Tool{tool})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return config["url"].(string)
}

func pageRequest(t *testing.T, url, name, args string, failed bool) (string, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":"` + strings.Repeat("<", 254) + `","method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	answer := toolRequest(t, url, body, nil, http.StatusOK)
	var response struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if len(answer) > 8000 || !utf8.ValidString(answer) || json.Unmarshal([]byte(answer), &response) != nil ||
		response.Result.IsError != failed || len(response.Result.Content) == 0 {
		t.Fatalf("bad %s response (%d bytes, isError %v)", name, len(answer), response.Result.IsError)
	}
	text := response.Result.Content[0].Text
	before, args, ok := strings.Cut(text, "\n\n[More output: read_tool_result ")
	if ok && (!strings.HasSuffix(args, "]") || !json.Valid([]byte(strings.TrimSuffix(args, "]")))) {
		t.Fatal("invalid continuation")
	}
	return before, strings.TrimSuffix(args, "]")
}

func TestToolPagesLossless(t *testing.T) {
	for _, failed := range []bool{false, true} {
		var calls atomic.Int32
		text := strings.Repeat("a🌍\n\t\x01\"\\<>&\u2028\u2029", 5000)
		source := toolFixture(func(context.Context, json.RawMessage) (string, error) {
			calls.Add(1)
			if failed {
				return "private", ToolError(text)
			}
			return text, nil
		})
		source.Name = strings.Repeat("z", 128)
		url := pageServer(t, source)
		part, cursor := pageRequest(t, url, source.Name, "{}", failed)
		if cursor == "" || !strings.Contains(cursor, source.Name) {
			t.Fatal("missing continuation")
		}
		var got strings.Builder
		got.WriteString(part)
		for n := 0; cursor != ""; n++ {
			if n > 100 {
				t.Fatal("pagination did not end")
			}
			part, cursor = pageRequest(t, url, ReadToolResult, cursor, failed)
			got.WriteString(part)
		}
		if got.String() != text || calls.Load() != 1 {
			t.Fatalf("got %d of %d bytes after %d calls", got.Len(), len(text), calls.Load())
		}
	}
}

func TestToolPagesScopedAndRepeatable(t *testing.T) {
	text := strings.Repeat("tool data", 2500)
	var calls atomic.Int32
	tool := toolFixture(func(context.Context, json.RawMessage) (string, error) { calls.Add(1); return text, nil })
	url, other := pageServer(t, tool), pageServer(t, tool)
	_, cursor := pageRequest(t, url, tool.Name, "{}", false)
	pageRequest(t, other, ReadToolResult, cursor, true)
	for _, invalid := range []string{"{}", `{"tool":"read_test","cursor":"absent"}`, strings.Replace(cursor, tool.Name, "other", 1), strings.Replace(cursor, "{", `{"tool":"other",`, 1)} {
		if _, next := pageRequest(t, url, ReadToolResult, invalid, true); next != "" {
			t.Fatal("unexpected continuation")
		}
	}
	part, next := pageRequest(t, url, ReadToolResult, cursor, false)
	if replay, again := pageRequest(t, url, ReadToolResult, cursor, false); part != replay || next != again || next == "" || calls.Load() != 1 {
		t.Fatal("repeated cursor changed output or reran the tool")
	}
	for range 16 {
		pageRequest(t, url, tool.Name, "{}", false)
	}
	pageRequest(t, url, ReadToolResult, cursor, true)
	if calls.Load() != 17 {
		t.Fatal("expired cursor re-executed its source")
	}
	tool.Name = ReadToolResult
	if _, stop, err := ServeTools(t.Context(), []Tool{tool}); err == nil {
		stop()
		t.Fatal("allowed shadowing the continuation tool")
	}
}

func TestToolPageWireLimit(t *testing.T) {
	envelope, _ := json.Marshal(fields{"jsonrpc": "2.0", "id": 12, "result": toolResult("", false)})
	for _, n := range []int{0, 8000 - len(envelope), 8001 - len(envelope)} {
		text := strings.Repeat("x", n)
		url := pageServer(t, toolFixture(func(context.Context, json.RawMessage) (string, error) {
			return text, nil
		}))
		answer := toolRequest(t, url, callFixture, nil, http.StatusOK)
		if len(answer) > 8000 || strings.Contains(answer, ReadToolResult) != (n+len(envelope) > 8000) ||
			!strings.Contains(answer, `"isError":false`) || n == 0 && !strings.Contains(answer, `"text":""`) {
			t.Fatalf("wrong paging at %d bytes: %d", n+len(envelope), len(answer))
		}
	}
}

func TestToolPagesWithImages(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		png := Image{Data: testPNG, MIMEType: "image/png"}
		if oversized {
			raw, _ := base64.StdEncoding.DecodeString(testPNG)
			png.Data = base64.StdEncoding.EncodeToString(append(raw, make([]byte, 8000)...))
		}
		url := pageServer(t, toolFixture(func(ctx context.Context, _ json.RawMessage) (string, error) {
			if !AttachToolImages(ctx, []Image{png}) {
				t.Error("image rejected before paging")
			}
			return strings.Repeat("word", 4000), nil
		}))
		answer := toolRequest(t, url, callFixture, nil, http.StatusOK)
		if len(answer) > 8000 || !strings.Contains(answer, ReadToolResult) ||
			strings.Contains(answer, png.Data) == oversized || strings.Contains(answer, "Images omitted") != oversized {
			t.Fatalf("wrong mixed result, oversized=%v", oversized)
		}
	}
}

func TestToolPagesRetainTypedImages(t *testing.T) {
	image := func(n int) Image {
		png, err := base64.StdEncoding.DecodeString(testPNG)
		if err != nil {
			t.Fatal(err)
		}
		return Image{Data: base64.StdEncoding.EncodeToString(append(png, make([]byte, n)...)), MIMEType: "image/png"}
	}
	trio := []Image{image(3020), image(3380), image(3670)}
	longID := `"` + strings.Repeat("<", 254) + `"`
	for _, tc := range []struct {
		name, text      string
		firstID, nextID string
		want            []Image
		oversize        int
	}{
		{"images-only", "", longID, longID, trio, 0},
		{"mixed", strings.Repeat("café\n", 4000), longID, longID, trio, 0},
		{"oversized-sibling", "caption", longID, longID, trio, 9000},
		{"over-transport-sibling", "caption", longID, longID, trio, 800000},
		{"larger-request-id", strings.Repeat("A", 15000), "1", longID, trio, 0},
		{"fits-only-last-page", strings.Repeat("A", 15000), "1", "2", []Image{image(5820)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.want
			if tc.oversize != 0 {
				input = slices.Insert(slices.Clone(input), 1, image(tc.oversize))
			}
			var calls atomic.Int32
			source := toolFixture(func(ctx context.Context, _ json.RawMessage) (string, error) {
				calls.Add(1)
				if !AttachToolImages(ctx, input) {
					t.Error("rejected valid attachments")
				}
				return tc.text, nil
			})
			url := pageServer(t, source)
			var got []Image
			var text strings.Builder
			name, args, id := source.Name, "{}", tc.firstID
			for n := 0; n < 20; n++ {
				request := `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
				answer := toolRequest(t, url, request, nil, http.StatusOK)
				var reply struct {
					Result struct {
						IsError bool
						Content []struct{ Type, Text, Data, MIMEType string }
					}
				}
				if len(answer) > toolWireLimit || json.Unmarshal([]byte(answer), &reply) != nil || reply.Result.IsError {
					t.Fatalf("bad page (%d bytes)", len(answer))
				}
				if name == ReadToolResult && toolRequest(t, url, request, nil, http.StatusOK) != answer {
					t.Fatal("continuation changed on repeat")
				}
				args = ""
				for _, part := range reply.Result.Content {
					switch part.Type {
					case "text":
						prefix, rest, more := strings.Cut(part.Text, "\n\n[More output: read_tool_result ")
						text.WriteString(prefix)
						if more {
							args = strings.TrimSuffix(rest, "]")
						}
					case "image":
						got = append(got, Image{Data: part.Data, MIMEType: part.MIMEType})
					default:
						t.Fatal("unexpected content type")
					}
				}
				if args == "" {
					break
				}
				name, id = ReadToolResult, tc.nextID
			}
			if args != "" {
				t.Fatal("continuation loop")
			}
			body := text.String()
			if tc.oversize != 0 {
				if !strings.HasPrefix(body, imagesOmitted) {
					t.Fatal("no explicit omission notice")
				}
				body = strings.TrimPrefix(body, imagesOmitted)
			}
			if !slices.Equal(got, tc.want) || body != tc.text || calls.Load() != 1 {
				t.Fatalf("received %d/%d images, %d/%d text bytes, %d calls", len(got), len(tc.want), len(body), len(tc.text), calls.Load())
			}
		})
	}
}
