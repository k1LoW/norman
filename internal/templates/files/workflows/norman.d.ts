// norman-sdk-version: 6
// Type definitions for the norman workflow SDK. Placed by `norman init` / `norman types`.
// Do not edit: `norman types` overwrites this file.

export interface Schema<T> {
  readonly __type?: T;
}

export declare const s: {
  string(desc?: string): Schema<string>;
  int(desc?: string): Schema<number>;
  bool(desc?: string): Schema<boolean>;
  array<T>(item: Schema<T>, desc?: string): Schema<T[]>;
  object<P extends Record<string, Schema<unknown>>>(
    props: P,
  ): Schema<{ [K in keyof P]: P[K] extends Schema<infer U> ? U : never }>;
};

/** Fail the job with a reason. It cannot be caught. */
export declare function fail(reason: string): never;

/** A value that lets several agent steps share one claude conversation. */
export interface Session {
  readonly __session: number;
}

export interface AgentResult<T> {
  ok: boolean;
  status: "succeeded" | "failed";
  summary: string;
  /** Absolute path of the step directory. */
  dir: string;
  outputs: T;
}

/** A message told to the job with `norman tell`. */
export interface Message {
  readonly id: string;
  readonly text: string;
}

export interface CommandResult<T = unknown> {
  ok: boolean;
  status: "succeeded" | "failed";
  exit_code: number;
  stdout_tail: string;
  stderr_tail: string;
  dir: string;
  /** stdout parsed as JSON, or {} when stdout is not JSON. */
  outputs: T;
  /**
   * Set on a poll with wakeOnMessage that received messages told to the job. outputs is the last
   * check's, which always ran before the poll ended. until returned true if that check was the
   * one that ended the poll, and has not returned true if a message woke it.
   */
  messages?: Message[];
  /** True when a message ended the poll before until returned true. */
  woken?: boolean;
}

export interface WorktreeResult {
  repo: string;
  branch: string;
  path: string;
  claimed: boolean;
}

export interface AgentOptions<T> {
  prompt: string;
  session?: Session;
  outputs?: Schema<T>;
  label?: string;
  /** Duration such as "30m" or "2h". */
  timeout?: string;
  cwd?: string;
  addDirs?: string[];
  /**
   * Passed to claude as --model, an alias such as "opus" or a full model id. A session keeps
   * the model it was started with: a later step of the session may leave it out, and naming
   * another one fails the step.
   */
  model?: string;
  allowFailure?: boolean;
}

export interface CommandOptions {
  label?: string;
  timeout?: string;
  cwd?: string;
  allowFailure?: boolean;
}

export interface PollOptions<T> {
  every: string;
  timeout: string;
  until: (outputs: T) => boolean;
  label?: string;
  state?: "external";
  cwd?: string;
  /** End the poll as soon as a message told to the job waits to be received, and receive it. */
  wakeOnMessage?: boolean;
}

export interface WaitPollOptions<T> {
  every: string;
  /** Leave it out to keep checking until another branch wins. A timed out poll drops out. */
  timeout?: string;
  until: (outputs: T) => boolean;
  cwd?: string;
}

/** One branch of w.any(), made with w.wait. T is the value the branch gives when it wins. */
export interface Wait<T> {
  readonly __wait: T;
}

export interface WaitBuilders {
  /** Wins with the answer. The question is withdrawn when another branch wins. */
  ask(question: string, options?: string[]): Wait<string>;
  /** Wins with the check that made until return true. */
  poll<T = any>(argv: string[], opts: WaitPollOptions<T>): Wait<CommandResult<T>>;
  /** Wins with the messages told to the job, once there is at least one. */
  messages(): Wait<Message[]>;
  /** Wins once the duration, such as "72h", has passed since w.any() began. */
  timer(after: string): Wait<null>;
}

/**
 * The branch that won, by its index in the array given to w.any(). A literal array narrows value
 * by index. An array whose length is not known, such as one built with map or a spread, gives
 * index as a number and value as the union of the branches' values.
 */
export type AnyResult<B extends readonly Wait<unknown>[]> = number extends B["length"]
  ? { index: number; value: B[number] extends Wait<infer U> ? U : never }
  : {
      [K in keyof B]: K extends `${infer I extends number}`
        ? { index: I; value: B[K] extends Wait<infer U> ? U : never }
        : never;
    }[number];

export interface Workflow {
  agent<T = {}>(opts: AgentOptions<T>): AgentResult<T>;
  command<T = unknown>(argv: string[], opts?: CommandOptions): CommandResult<T>;
  poll<T = any>(argv: string[], opts: PollOptions<T>): CommandResult<T>;
  ask(question: string, options?: string[]): string;
  /** Waits made with w.wait, to pass to w.any(). */
  readonly wait: WaitBuilders;
  /**
   * Waits for the branches and returns the first that wins, like Promise.any. A branch that
   * fails drops out and the others keep waiting. It throws when every branch fails. An answered
   * question wins over every other branch, so an answer norman answer accepted is never lost,
   * even one given after a timer's time has passed but before norman noticed. Otherwise the
   * lowest index wins among the branches done at the same time.
   */
  any<const B extends readonly Wait<unknown>[]>(
    branches: B & (B extends readonly [] ? "w.any() needs at least one branch" : unknown),
  ): AnyResult<B>;
  /** The messages told to the job that the workflow has not received yet, oldest first. */
  messages(): Message[];
  worktree(opts: { branch: string; repo?: string; existing?: boolean }): WorktreeResult;
  session(): Session;
  /**
   * The normalized subject, which keeps two jobs of one workflow off the same target. A PR, issue
   * or Discussion is owner/repo#number, and one of its comments is owner/repo#number/<anchor>,
   * such as owner/repo#123/issuecomment-456. Any other subject, an organization Discussion
   * URL among them, is kept as given. undefined for
   * issues without a subject.
   */
  readonly subject: string | undefined;
  /**
   * The subject as given when the issue was filed, such as a URL; the same as subject when it was
   * given normalized.
   */
  readonly subjectRaw: string | undefined;
  /** owner/repo of a GitHub subject, undefined for other subjects. */
  readonly repo: string | undefined;
  readonly params: Record<string, unknown>;
  /** The body at filing time, not the current body of the issue file. */
  readonly request: string;
  /**
   * Absolute path of the read-only export of playbooks/ and settings/ at workflow_rev. The path
   * stays the same when the job is retried, while its contents follow workflow_rev.
   */
  readonly ledger: string;
}
