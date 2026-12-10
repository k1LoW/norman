package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"

	"github.com/hajimehoshi/ekuma"
)

// Ekuma runs workflows on github.com/hajimehoshi/ekuma. The VM exposes only ECMAScript built-ins;
// nothing that reaches the outside world (fetch, timers, console, files, env) is added.
type Ekuma struct{}

func (Ekuma) Run(parent context.Context, b *Bundle, env Env, host Host) (bool, error) { //nostyle:recvtype
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stopped := false
	stop := func() {
		stopped = true
		cancel()
	}

	var vm ekuma.VM
	if env.Clock != nil {
		vm.SetClock(env.Clock)
	}
	vm.SetRandomSource(rand.NewPCG(env.Seed[0], env.Seed[1]))

	script, err := vm.ParseScript(ctx, SDKFile, sdkSource)
	if err != nil {
		return false, fmt.Errorf("sdk: %w", err)
	}
	factory, err := script.Evaluate(ctx)
	if err != nil {
		return false, fmt.Errorf("sdk: %w", err)
	}

	hostObj := vm.ValueOf(map[string]any{})
	_ = hostObj.Set(ctx, "call", vm.FuncOf("call", func(cctx context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		if stopped {
			return nil, nil
		}
		c := Call{}
		if len(args) > 0 {
			c.Kind = args[0].String()
		}
		if len(args) > 1 {
			c.Args = json.RawMessage(args[1].String())
		}
		if len(args) > 2 {
			c.Site = args[2].String()
		}
		if len(args) > 3 && args[3].Type() == ekuma.TypeFunction {
			fn := args[3]
			c.Until = func(outputs json.RawMessage) (bool, error) {
				r, err := fn.Invoke(cctx, string(outputs))
				if err != nil {
					return false, err
				}
				return r.Truthy(), nil
			}
		}
		res, s := host.Call(c)
		if s {
			stop()
			return nil, nil
		}
		return string(res), nil
	}))
	_ = hostObj.Set(ctx, "fail", vm.FuncOf("fail", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		reason := ""
		if len(args) > 0 {
			reason = args[0].String()
		}
		host.Fail(reason)
		stop()
		return nil, nil
	}))

	sdk, err := factory.Invoke(ctx, hostObj)
	if err != nil {
		return false, fmt.Errorf("sdk: %w", err)
	}
	sExp, _ := sdk.Get(ctx, "s")
	failExp, _ := sdk.Get(ctx, "fail")
	makeW, _ := sdk.Get(ctx, "makeW")
	normanMod := vm.NewSyntheticModule("norman", map[string]ekuma.Value{"s": sExp, "fail": failExp})
	vm.SetModuleLoader(func(_ context.Context, req ekuma.ModuleRequest) (*ekuma.Module, error) {
		if req.Specifier == "norman" {
			return normanMod, nil
		}
		return nil, fmt.Errorf("cannot import %q", req.Specifier)
	})

	result := func(err error) (bool, error) {
		if stopped {
			return false, nil
		}
		if err != nil && errors.Is(err, context.Canceled) && parent.Err() != nil {
			return false, parent.Err()
		}
		return false, err
	}

	mod, err := vm.ParseModule(ctx, BundleFile, b.JS)
	if err != nil {
		return result(err)
	}
	if err := mod.LoadRequestedModules(ctx); err != nil {
		return result(err)
	}
	if err := mod.Link(ctx); err != nil {
		return result(err)
	}
	if _, err := mod.Evaluate(ctx); err != nil {
		return result(err)
	}
	if _, err := vm.AwaitJobs(ctx); err != nil {
		return result(err)
	}
	ns, err := mod.Namespace(ctx)
	if err != nil {
		return result(err)
	}
	def, err := ns.Get(ctx, "default")
	if err != nil {
		return result(err)
	}
	if def.Type() != ekuma.TypeFunction {
		return false, errors.New("workflow has no default export function")
	}
	wctx := map[string]any{
		"params":  jsonValue(env.Params),
		"request": env.Request,
		"ledger":  env.Ledger,
	}
	// Absent keys read as undefined in JavaScript, matching w.subject's type.
	if env.Subject != "" {
		wctx["subject"] = env.Subject
	}
	if env.SubjectRaw != "" {
		wctx["subjectRaw"] = env.SubjectRaw
	}
	if env.Repo != "" {
		wctx["repo"] = env.Repo
	}
	w, err := makeW.Invoke(ctx, wctx)
	if err != nil {
		return result(err)
	}
	ret, err := def.Invoke(ctx, w)
	if err != nil {
		return result(err)
	}
	if ret.IsPromise() {
		if _, err := vm.AwaitJobs(ctx); err != nil {
			return result(err)
		}
		if st, v := ret.PromiseState(); st == ekuma.PromiseRejected {
			return result(fmt.Errorf("workflow rejected: %s", v.String()))
		}
	}
	if stopped {
		return false, nil
	}
	return true, nil
}

// jsonValue converts params into plain maps and slices that ekuma's ValueOf understands.
func jsonValue(v any) any {
	if v == nil {
		return map[string]any{}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}
