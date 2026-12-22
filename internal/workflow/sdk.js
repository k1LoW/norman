(function (host) {
  "use strict";
  var SDK_FILE = "norman-sdk.js";

  // The call site is the first stack frame outside this file, the line and column in the
  // bundled workflow, used to detect replay mismatches.
  function site() {
    var lines = String(new Error().stack || "").split("\n").slice(1);
    for (var i = 0; i < lines.length; i++) {
      var l = lines[i];
      if (l.indexOf(SDK_FILE) >= 0) continue;
      var m = l.match(/\(([^()]*:\d+:\d+)\)\s*$/) || l.match(/at (\S+:\d+:\d+)\s*$/);
      if (m) return m[1];
    }
    return "";
  }

  function call(kind, args, until) {
    var r = host.call(kind, JSON.stringify(args === undefined ? null : args), site(), until);
    return r === undefined ? undefined : JSON.parse(r);
  }

  function Schema(json) {
    this.json = json;
  }
  function withDesc(o, d) {
    if (d !== undefined) o.description = String(d);
    return new Schema(o);
  }
  var s = Object.freeze({
    string: function (d) { return withDesc({ type: "string" }, d); },
    int: function (d) { return withDesc({ type: "integer" }, d); },
    bool: function (d) { return withDesc({ type: "boolean" }, d); },
    array: function (item, d) {
      if (!(item instanceof Schema)) throw new TypeError("s.array: item must be a schema");
      return withDesc({ type: "array", items: item.json }, d);
    },
    object: function (props) {
      var p = {};
      var keys = Object.keys(props);
      for (var i = 0; i < keys.length; i++) {
        if (!(props[keys[i]] instanceof Schema)) throw new TypeError("s.object: " + keys[i] + " must be a schema");
        p[keys[i]] = props[keys[i]].json;
      }
      return new Schema({ type: "object", properties: p, required: keys, additionalProperties: false });
    },
  });

  function fail(reason) {
    host.fail(String(reason));
    throw new Error("unreachable");
  }

  function stepError(kind, label, r) {
    var detail = r.summary || r.stderr_tail || r.status;
    var e = new Error(kind + (label ? " " + label : "") + " failed: " + detail);
    e.result = r;
    return e;
  }

  function str(v, name) {
    if (v === undefined) return undefined;
    if (typeof v !== "string") throw new TypeError(name + " must be a string");
    return v;
  }

  function argv(a, name) {
    if (!Array.isArray(a) || a.length === 0) throw new TypeError(name + ": argv must be a non-empty array");
    return a.map(String);
  }

  function Wait(kind, args, until) {
    this.kind = kind;
    this.args = args;
    this.until = until;
  }

  var wait = Object.freeze({
    ask: function (question, options) {
      if (typeof question !== "string") throw new TypeError("wait.ask: question must be a string");
      return new Wait("ask", { question: question, options: (options || []).map(String) });
    },
    poll: function (a, opts) {
      if (!opts || typeof opts.until !== "function") throw new TypeError("wait.poll: until is required");
      if (typeof opts.every !== "string") throw new TypeError("wait.poll: every is required");
      var args = {
        argv: argv(a, "wait.poll"),
        every: opts.every,
        timeout: str(opts.timeout, "timeout"),
        cwd: str(opts.cwd, "cwd"),
      };
      return new Wait("poll", args, opts.until);
    },
    messages: function () {
      return new Wait("messages", {});
    },
    timer: function (after) {
      if (typeof after !== "string") throw new TypeError("wait.timer: after must be a duration string");
      return new Wait("timer", { after: after });
    },
  });

  function makeW(ctx) {
    var w = {
      wait: wait,
      any: function (branches) {
        if (!Array.isArray(branches) || branches.length === 0) throw new TypeError("any: branches must be a non-empty array");
        for (var i = 0; i < branches.length; i++) {
          if (!(branches[i] instanceof Wait)) throw new TypeError("any: branch " + i + " must be made with w.wait");
        }
        var args = {
          branches: branches.map(function (b) { return { kind: b.kind, args: b.args }; }),
        };
        var r = call("any", args, function (probeJSON) {
          var p = JSON.parse(probeJSON);
          var b = branches[p.branch];
          return !!(b && b.until && b.until(p.outputs));
        });
        if (r.index === undefined) {
          var e = new Error("any failed: " + (r.errors || []).map(function (x) { return x.index + ": " + x.reason; }).join("; "));
          e.errors = r.errors;
          throw e;
        }
        return { index: r.index, value: r.value === undefined ? null : r.value };
      },
      agent: function (opts) {
        if (!opts || typeof opts.prompt !== "string") throw new TypeError("agent: prompt is required");
        var args = {
          prompt: opts.prompt,
          session: opts.session ? opts.session.__session : undefined,
          outputs: opts.outputs ? opts.outputs.json : undefined,
          label: str(opts.label, "label"),
          timeout: str(opts.timeout, "timeout"),
          cwd: str(opts.cwd, "cwd"),
          addDirs: opts.addDirs ? opts.addDirs.map(String) : undefined,
          model: str(opts.model, "model"),
          allowFailure: !!opts.allowFailure,
        };
        var r = call("agent", args);
        if (!r.ok && !args.allowFailure) throw stepError("agent", args.label, r);
        return r;
      },
      command: function (a, opts) {
        opts = opts || {};
        var args = {
          argv: argv(a, "command"),
          label: str(opts.label, "label"),
          timeout: str(opts.timeout, "timeout"),
          cwd: str(opts.cwd, "cwd"),
          allowFailure: !!opts.allowFailure,
        };
        var r = call("command", args);
        if (!r.ok && !args.allowFailure) throw stepError("command", args.label, r);
        return r;
      },
      poll: function (a, opts) {
        if (!opts || typeof opts.until !== "function") throw new TypeError("poll: until is required");
        if (typeof opts.every !== "string" || typeof opts.timeout !== "string") {
          throw new TypeError("poll: every and timeout are required");
        }
        var args = {
          argv: argv(a, "poll"),
          every: opts.every,
          timeout: opts.timeout,
          label: str(opts.label, "label"),
          state: str(opts.state, "state"),
          cwd: str(opts.cwd, "cwd"),
          // Left out when unset, so that the args hash of polls recorded before the option existed
          // still matches.
          wakeOnMessage: opts.wakeOnMessage ? true : undefined,
        };
        var until = opts.until;
        var r = call("poll", args, function (outputsJSON) {
          return !!until(JSON.parse(outputsJSON));
        });
        if (!r.ok) throw stepError("poll", args.label, r);
        return r;
      },
      ask: function (question, options) {
        if (typeof question !== "string") throw new TypeError("ask: question must be a string");
        return call("ask", { question: question, options: (options || []).map(String) });
      },
      messages: function () {
        return call("messages", {});
      },
      worktree: function (opts) {
        if (!opts || typeof opts.branch !== "string") throw new TypeError("worktree: branch is required");
        return call("worktree", { branch: opts.branch, repo: str(opts.repo, "repo"), existing: !!opts.existing });
      },
      session: function () {
        var r = call("session", {});
        return Object.freeze({ __session: r.id });
      },
      subject: ctx.subject,
      subjectRaw: ctx.subjectRaw,
      repo: ctx.repo,
      params: ctx.params || {},
      request: ctx.request,
      ledger: ctx.ledger,
    };
    return Object.freeze(w);
  }

  return { s: s, fail: fail, makeW: makeW };
})
