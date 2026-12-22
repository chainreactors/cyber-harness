package playwright

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
)

type dragTrace struct {
	Points []struct {
		X       float64 `json:"x"`
		Y       float64 `json:"y"`
		Buttons int     `json:"buttons"`
	} `json:"points"`
	Release struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	} `json:"release"`
	Buttons int  `json:"buttons"`
	Trusted bool `json:"trusted"`
}

const sliderFixture = `<!DOCTYPE html>
<html><body style="margin:0">
<div id="handle" style="position:absolute;left:200px;top:40px;width:40px;height:40px;background:#888"></div>
<canvas id="bg" width="600" height="300" style="position:absolute;left:0;top:100px;width:300px;height:150px"></canvas>
<img id="piece" src="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='320' height='160'/%3E" style="position:absolute;left:400px;top:100px;width:160px;height:80px">
<div id="plain" style="position:absolute;left:10px;top:300px;width:50px;height:20px"></div>
<output id="result">idle</output>
<output id="trace"></output>
<script>
const handle = document.getElementById('handle');
let start = null, moves = 0, trusted = true, points = [];
handle.addEventListener('mousedown', e => { e.preventDefault(); start = {x: e.clientX, y: e.clientY}; moves = 0; trusted = e.isTrusted; points = [{...start, buttons: e.buttons}]; });
document.addEventListener('pointermove', e => { if (start) { points.push({x: e.clientX, y: e.clientY, buttons: e.buttons}); trusted = trusted && e.isTrusted; } });
document.addEventListener('pointerup', e => {
  if (start) document.getElementById('trace').textContent = JSON.stringify({points, release: {x: e.clientX, y: e.clientY}, buttons: e.buttons, trusted: trusted && e.isTrusted});
});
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

	for _, test := range []struct {
		name  string
		args  []string
		dx    float64
		dy    float64
		steps int
	}{
		{"horizontal", []string{"137", "--steps", "12"}, 137, 0, 12},
		{"diagonal", []string{"30", "-8"}, 30, -8, 20},
		{"reverse", []string{"-137"}, -137, 0, 20},
		{"vertical", []string{"0", "90"}, 0, 90, 20},
		{"zero", []string{"0"}, 0, 0, 20},
		{"single-step", []string{"137", "--steps", "1"}, 137, 0, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"drag-by", "slider", "#handle"}, test.args...)
			execString(t, cmd, ctx, args)
			want := fmt.Sprintf("dx=%g dy=%g moves=%d trusted=true", test.dx, test.dy, test.steps)
			if got := execString(t, cmd, ctx, []string{"inner-text", "slider", "#result"}); !strings.Contains(got, want) {
				t.Fatalf("drag = %q, want %q", got, want)
			}
			var trace dragTrace
			out := execString(t, cmd, ctx, []string{"inner-text", "slider", "#trace"})
			if err := json.Unmarshal([]byte(out), &trace); err != nil {
				t.Fatalf("drag trace %q: %v", out, err)
			}
			if len(trace.Points) != test.steps+1 || trace.Buttons != 0 || !trace.Trusted {
				t.Fatalf("drag events = %+v", trace)
			}
			start := trace.Points[0]
			end := trace.Points[len(trace.Points)-1]
			if end.X != start.X+test.dx || end.Y != start.Y+test.dy || trace.Release.X != end.X || trace.Release.Y != end.Y {
				t.Fatalf("drag endpoints = %+v -> %+v, release = %+v", start, end, trace.Release)
			}
			for _, point := range trace.Points {
				if point.Buttons != 1 {
					t.Fatalf("drag button released during movement: %+v", point)
				}
			}
			distance := math.Hypot(test.dx, test.dy)
			if distance == 0 {
				for i, point := range trace.Points[1:] {
					if point.X != start.X || point.Y != start.Y {
						t.Fatalf("zero drag drifted at step %d: %+v != %+v", i+1, point, start)
					}
				}
				return
			}
			if test.steps == 1 {
				return
			}
			progress := make([]float64, len(trace.Points))
			maxDeviation := 0.0
			minCurve, maxCurve := math.Inf(1), math.Inf(-1)
			for i, point := range trace.Points[1:] {
				x, y := point.X-start.X, point.Y-start.Y
				p := (x*test.dx + y*test.dy) / (distance * distance)
				if p < progress[i]-1e-6 || p > 1+1e-6 {
					t.Fatalf("drag reversed or overshot at step %d: %g -> %g", i+1, progress[i], p)
				}
				progress[i+1] = p
				lateral := (y*test.dx - x*test.dy) / distance
				maxDeviation = max(maxDeviation, math.Abs(lateral))
				if p > 0.05 && p < 0.95 {
					curve := lateral / (4 * p * (1 - p))
					minCurve, maxCurve = min(minCurve, curve), max(maxCurve, curve)
				}
			}
			third := test.steps / 3
			if progress[third] <= 2*(1-progress[test.steps-third]) {
				t.Fatalf("drag did not decelerate: progress = %v", progress)
			}
			if maxDeviation < 0.1 || maxDeviation > 10 {
				t.Fatalf("drag curve deviation = %g pixels", maxDeviation)
			}
			if maxCurve-minCurve < 0.05 {
				t.Fatalf("drag curve lacks micro-jitter: range = [%g, %g]", minCurve, maxCurve)
			}
		})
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
