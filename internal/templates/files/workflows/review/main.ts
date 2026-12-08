import type { Workflow } from "norman";

export default function review(w: Workflow) {
  const [repo, num] = w.subject!.split("#");
  let reviewed = "";
  for (;;) {
    const pr = w.poll(["gh", "pr", "view", num, "-R", repo, "--json", "state,headRefOid"], {
      label: "await push",
      every: "30m",
      timeout: "30d",
      state: "review",
      until: (o: { state: string; headRefOid: string }) => o.state !== "OPEN" || o.headRefOid !== reviewed,
    });
    const { state, headRefOid } = pr.outputs as { state: string; headRefOid: string };
    if (state !== "OPEN") return;
    reviewed = headRefOid;
    const r = w.agent({
      label: "review",
      timeout: "30m",
      prompt: `/review ${w.subject} して /one-page-html して /yomiyasu。HTML は report.html という名前で保存して`,
    });
    w.command(["mo", "-t", "review", `${r.dir}/report.html`]);
  }
}
