package playwright

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const (
	dragByUsage       = "playwright drag-by: usage: playwright drag-by <session> <selector> <dx> [dy] [--steps N]"
	defaultDragSteps  = 20
	dragStepInterval  = 10 * time.Millisecond
	dragCurveRatio    = 0.04
	dragMaxCurvePx    = 8.0
	boundingBoxScript = `() => {
	const r = this.getBoundingClientRect();
	const box = {x: r.x, y: r.y, width: r.width, height: r.height};
	if (this instanceof HTMLImageElement) {
		box.natural_width = this.naturalWidth;
		box.natural_height = this.naturalHeight;
	} else if (this instanceof HTMLCanvasElement) {
		box.natural_width = this.width;
		box.natural_height = this.height;
	}
	return box;
}`
)

type dragByOpts struct {
	session  string
	selector string
	offset   proto.Point
	steps    int
}

type elementBox struct {
	X             float64 `json:"x"`
	Y             float64 `json:"y"`
	Width         float64 `json:"width"`
	Height        float64 `json:"height"`
	NaturalWidth  float64 `json:"natural_width,omitempty"`
	NaturalHeight float64 `json:"natural_height,omitempty"`
}

func parseDragByOpts(args []string) (dragByOpts, error) {
	opts := dragByOpts{steps: defaultDragSteps}
	var positional []string
	for i := 0; i < len(args); i++ {
		if args[i] != "--steps" {
			positional = append(positional, args[i])
			continue
		}
		if i+1 >= len(args) {
			return opts, errors.New(dragByUsage)
		}
		i++
		steps, err := strconv.Atoi(args[i])
		if err != nil || steps < 1 {
			return opts, fmt.Errorf("playwright drag-by: --steps must be a positive integer, got %q", args[i])
		}
		opts.steps = steps
	}
	if len(positional) < 3 || len(positional) > 4 {
		return opts, errors.New(dragByUsage)
	}
	opts.session, opts.selector = positional[0], positional[1]
	var offset [2]float64
	for i, raw := range positional[2:] {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return opts, fmt.Errorf("playwright drag-by: offset %q is not a number", raw)
		}
		offset[i] = value
	}
	opts.offset = proto.Point{X: offset[0], Y: offset[1]}
	return opts, nil
}

func dragByOffset(offset, curve proto.Point, t float64) proto.Point {
	remaining := 1 - t
	progress := 1 - remaining*remaining*remaining
	envelope := 4 * progress * (1 - progress)
	jitter := 0.12*math.Sin(6*math.Pi*t) + 0.06*math.Sin(14*math.Pi*t)
	return offset.Scale(progress).Add(curve.Scale(envelope * (1 + jitter)))
}

func (c *Command) execDragBy(ctx context.Context, args []string) (string, error) {
	opts, err := parseDragByOpts(args)
	if err != nil {
		return "", err
	}
	sess, err := c.getSession(opts.session)
	if err != nil {
		return "", err
	}
	return sess.withPage(ctx, func(page *rod.Page) (string, error) {
		el, err := findElement(page, opts.selector)
		if err != nil {
			return "", fmt.Errorf("playwright drag-by: element %q not found: %w", opts.selector, err)
		}
		if err := el.Hover(); err != nil {
			return "", fmt.Errorf("playwright drag-by: %w", err)
		}
		mouse := page.Mouse
		start := mouse.Position()
		perpendicular := proto.Point{X: -opts.offset.Y, Y: opts.offset.X}
		curve := perpendicular.Scale(min(dragCurveRatio, dragMaxCurvePx/math.Hypot(opts.offset.X, opts.offset.Y)))
		if err := mouse.Down(proto.InputMouseButtonLeft, 1); err != nil {
			return "", fmt.Errorf("playwright drag-by: %w", err)
		}
		for i := 1; i <= opts.steps; i++ {
			time.Sleep(dragStepInterval)
			if err := mouse.MoveTo(start.Add(dragByOffset(opts.offset, curve, float64(i)/float64(opts.steps)))); err != nil {
				_ = mouse.Up(proto.InputMouseButtonLeft, 1)
				return "", fmt.Errorf("playwright drag-by: %w", err)
			}
		}
		if err := mouse.Up(proto.InputMouseButtonLeft, 1); err != nil {
			return "", fmt.Errorf("playwright drag-by: %w", err)
		}
		_ = page.WaitStable(waitStableDur)
		end := mouse.Position()
		return fmt.Sprintf("Dragged %q by (%g, %g) in %d steps, released at (%g, %g)", opts.selector, opts.offset.X, opts.offset.Y, opts.steps, end.X, end.Y), nil
	})
}

func (c *Command) execBoundingBox(ctx context.Context, args []string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("playwright bounding-box: usage: playwright bounding-box <session> <selector>")
	}
	sess, err := c.getSession(args[0])
	if err != nil {
		return "", err
	}
	selector := strings.Join(args[1:], " ")
	return sess.withPage(ctx, func(page *rod.Page) (string, error) {
		el, err := findElement(page, selector)
		if err != nil {
			return "", fmt.Errorf("playwright bounding-box: element %q not found: %w", selector, err)
		}
		res, err := el.Eval(boundingBoxScript)
		if err != nil {
			return "", fmt.Errorf("playwright bounding-box: %w", err)
		}
		var box elementBox
		if err := res.Value.Unmarshal(&box); err != nil {
			return "", fmt.Errorf("playwright bounding-box: %w", err)
		}
		data, err := json.Marshal(box)
		return string(data), err
	})
}
