package playwright

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const sliderFixture = `<!DOCTYPE html>
<html><body style="margin:0">
<div id="handle" style="position:absolute;left:0;top:0;width:40px;height:40px;background:#888"></div>
<canvas id="bg" width="600" height="300" style="position:absolute;left:0;top:100px;width:300px;height:150px"></canvas>
<img id="piece" src="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='320' height='160'/%3E" style="position:absolute;left:400px;top:100px;width:160px;height:80px">
<div id="plain" style="position:absolute;left:10px;top:300px;width:50px;height:20px"></div>
<output id="result">idle</output>
<script>
const handle = document.getElementById('handle');
let start = null, moves = 0, trusted = true;
handle.addEventListener('mousedown', e => { e.preventDefault(); start = {x: e.clientX, y: e.clientY}; moves = 0; trusted = e.isTrusted; });
document.addEventListener('mousemove', e => { if (start) { moves++; trusted = trusted && e.isTrusted; } });
document.addEventListener('mouseup', e => {
  if (!start) return;
  trusted = trusted && e.isTrusted;
  document.getElementById('result').textContent = 'dx=' + (e.clientX - start.x) + ' dy=' + (e.clientY - start.y) + ' moves=' + moves + ' trusted=' + trusted;
  start = null;
});
</script>
</body></html>`

func TestIntegration_DragByAndBoundingBox(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, sliderFixture)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()
	ctx := context.Background()
	execString(t, cmd, ctx, []string{"open", srv.URL, "--session", "slider", "--timeout", "10"})

	execString(t, cmd, ctx, []string{"drag-by", "slider", "#handle", "137", "--steps", "12"})
	if got := execString(t, cmd, ctx, []string{"inner-text", "slider", "#result"}); !strings.Contains(got, "dx=137 dy=0 moves=12 trusted=true") {
		t.Fatalf("horizontal drag = %q", got)
	}

	execString(t, cmd, ctx, []string{"drag-by", "slider", "#handle", "30", "-8"})
	if got := execString(t, cmd, ctx, []string{"inner-text", "slider", "#result"}); !strings.Contains(got, "dx=30 dy=-8 moves=20 trusted=true") {
		t.Fatalf("diagonal drag with default steps = %q", got)
	}

	for _, test := range []struct {
		selector string
		want     elementBox
	}{
		{"#bg", elementBox{X: 0, Y: 100, Width: 300, Height: 150, NaturalWidth: 600, NaturalHeight: 300}},
		{"#piece", elementBox{X: 400, Y: 100, Width: 160, Height: 80, NaturalWidth: 320, NaturalHeight: 160}},
		{"#plain", elementBox{X: 10, Y: 300, Width: 50, Height: 20}},
	} {
		out := execString(t, cmd, ctx, []string{"bounding-box", "slider", test.selector})
		var got elementBox
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("bounding-box %s output %q: %v", test.selector, out, err)
		}
		if got != test.want {
			t.Fatalf("bounding-box %s = %+v, want %+v", test.selector, got, test.want)
		}
	}
}

func TestDragByRejectsInvalidArguments(t *testing.T) {
	cmd := New(t.TempDir())
	defer cmd.Close()
	for _, args := range [][]string{
		{"drag-by", "s", "#handle"},
		{"drag-by", "s", "#handle", "right"},
		{"drag-by", "s", "#handle", "10", "--steps", "0"},
		{"drag-by", "s", "#handle", "10", "--steps"},
		{"drag-by", "s", "#handle", "10", "2", "3"},
	} {
		if _, err := execStringErr(cmd, context.Background(), args); err == nil || !strings.Contains(err.Error(), "drag-by") {
			t.Fatalf("%v error = %v", args, err)
		}
	}
}
