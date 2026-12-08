import type { Workflow } from "norman";

export default function adhoc(w: Workflow) {
  w.agent({ prompt: w.request });
}
