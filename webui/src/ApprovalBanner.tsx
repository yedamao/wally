import { useCallback, useEffect, useState } from "react";
import { listApprovals, resolveApproval, type ApprovalDecision, type ApprovalRequest } from "./api";
import { Icon } from "./Icon";
import { useT } from "./i18n";

const BUSY_POLL_MS = 1500;
const IDLE_POLL_MS = 4000;

export function ApprovalBanner({ busy }: { busy: boolean }) {
  const t = useT();
  const [approvals, setApprovals] = useState<ApprovalRequest[]>([]);
  const [resolving, setResolving] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [nowMs, setNowMs] = useState(() => Date.now());

  const refresh = useCallback(async () => {
    try {
      const res = await listApprovals();
      setApprovals(res.approvals ?? []);
      setNowMs(Date.now());
    } catch {
      // Ignore transient poll failures (e.g. gateway offline or unmounted).
    }
  }, []);

  useEffect(() => {
    const poll = () => {
      if (typeof document !== "undefined" && document.visibilityState !== "visible") return;
      void refresh();
    };
    poll();
    const timer = setInterval(poll, busy ? BUSY_POLL_MS : IDLE_POLL_MS);
    const onVisible = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [busy, refresh]);

  useEffect(() => {
    if (approvals.length === 0) return;
    const tick = setInterval(() => setNowMs(Date.now()), 1000);
    return () => clearInterval(tick);
  }, [approvals.length]);

  const decide = async (req: ApprovalRequest, decision: ApprovalDecision) => {
    setResolving(req.id);
    setError("");
    try {
      await resolveApproval(req.id, decision);
      setApprovals((prev) => prev.filter((item) => item.id !== req.id));
    } catch (err) {
      setError((err as Error).message);
      void refresh();
    } finally {
      setResolving(null);
    }
  };

  if (approvals.length === 0) return null;

  return (
    <div className="approval-stack" role="region" aria-label={t("approvals.region")}>
      {approvals.map((req) => {
        const expMs = Date.parse(req.expires_at);
        const remainS = Number.isNaN(expMs) ? 0 : Math.max(0, Math.ceil((expMs - nowMs) / 1000));
        const isBusy = resolving === req.id;
        return (
          <div key={req.id} className="approval-card">
            <div className="approval-head">
              <div className="approval-title">
                <Icon name="alert" />
                <strong>{t("approvals.heading")}</strong>
                <code className="task-id">{req.tool}</code>
                <span className="approval-meta">
                  {req.session_key && <span className="mono">{req.session_key}</span>}
                  {remainS > 0 && <span>· {t("approvals.expiresIn", { seconds: remainS })}</span>}
                </span>
              </div>
              <div className="approval-actions">
                <button
                  type="button"
                  className="btn primary"
                  disabled={isBusy}
                  onClick={() => void decide(req, "allow")}
                >
                  <Icon name="check" />
                  {t("approvals.allow")}
                </button>
                <button
                  type="button"
                  className="btn ghost"
                  disabled={isBusy}
                  onClick={() => void decide(req, "allow_session")}
                >
                  {t("approvals.allowSession")}
                </button>
                <button
                  type="button"
                  className="btn ghost danger"
                  disabled={isBusy}
                  onClick={() => void decide(req, "deny")}
                >
                  <Icon name="x" />
                  {t("approvals.deny")}
                </button>
              </div>
            </div>
            {req.summary && <pre className="approval-summary">{req.summary}</pre>}
            {error && <p className="status-note" data-kind="error">{error}</p>}
          </div>
        );
      })}
    </div>
  );
}
