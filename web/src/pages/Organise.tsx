// Organise: review and run plans of moves over the storage pool.
//
// A plan is written elsewhere (by a planning session with read-only access)
// and imported here. Nothing moves until it's run from this page. Each op is
// a no-overwrite rename that re-checks its source first; every step is
// journaled, finished ops can be undone, and interrupted ones recovered.
// Runs, undos and deletes confirm server-side with the plan id (the page
// sends it; Run all, undos and deletes have the user type it first).
//
// Layout: one plan at a time (picked from a modal in the topbar), a compact
// plan card, one-line batches and two-line ops. Detail that doesn't need to
// be on screen (op ids, keepers, notes, what each action does) lives in
// hover popups.

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { api } from "../api/client";
import type {
  Job,
  OrgBatch,
  OrgOp,
  OrgOpState,
  OrgOpsPage,
  OrgOverview,
  OrgPlanDetail,
  OrgPlanSummary,
  OrgRecord,
  OrgRoot,
} from "../api/types";
import { fmtBytes, fmtDateTime, fmtRelative, fmtTime } from "../lib/format";
import { TopbarActions } from "../shell/Layout";
import { useJobs, useOrganiseRev } from "../state/live";
import { EmptyState, Spinner } from "../ui/bits";
import { useConfirm } from "../ui/Confirm";
import { Icon } from "../ui/Icon";
import { Tip } from "../ui/Tip";
import { useToast } from "../ui/Toast";
import { JobPanel } from "./Storage";

const ROW_CHOICES = [25, 50, 100, 200, 500, 1000];
const ROWS_KEY = "organise.rows";

function loadRows(): number {
  try {
    const n = Number(window.localStorage.getItem(ROWS_KEY));
    return ROW_CHOICES.includes(n) ? n : 50;
  } catch {
    return 50;
  }
}

type Selection = { all?: boolean; batches?: string[]; ops?: string[] };

export function OrganisePage() {
  const [planId, setPlanId] = useState<string | null>(null);
  const [picking, setPicking] = useState(false);
  const [importError, setImportError] = useState<string | null>(null);
  const [importWarnings, setImportWarnings] = useState<string[]>([]);
  const fileInput = useRef<HTMLInputElement>(null);
  const toast = useToast();
  const queryClient = useQueryClient();
  const anyRev = useOrganiseRev("*");

  const { data } = useQuery({
    queryKey: ["organise"],
    queryFn: () => api<OrgOverview>("/api/organise"),
  });
  useEffect(() => {
    queryClient.invalidateQueries({ queryKey: ["organise"] });
  }, [anyRev, queryClient]);

  async function importFile(file: File) {
    setImportError(null);
    setImportWarnings([]);
    try {
      const text = await file.text();
      const res = await api<{ plan: OrgPlanSummary; warnings: string[] | null }>(
        "/api/organise/plans",
        { method: "POST", rawBody: text },
      );
      toast("ok", `imported ${res.plan.id} (${res.plan.ops} ops). Nothing has moved.`);
      setImportWarnings(res.warnings ?? []);
      setPlanId(res.plan.id);
      queryClient.invalidateQueries({ queryKey: ["organise"] });
    } catch (e) {
      setImportError(e instanceof Error ? e.message : String(e));
    }
  }

  if (!data) {
    return (
      <div className="page">
        <Spinner />
      </div>
    );
  }
  if (!data.configured) {
    return (
      <div className="page">
        <EmptyState
          icon="organise"
          title="No organise roots configured"
          hint={
            <>
              Add the pool under <span className="mono">organise.roots</span> in config.yaml
              and restart the panel.
            </>
          }
        />
      </div>
    );
  }

  const plans = data.plans;
  const active = plans.find((p) => p.id === planId) ?? plans[0];

  return (
    <div className="page">
      <TopbarActions>
        {plans.length > 0 && active && (
          <button
            className="btn btn-sm org-plan-btn"
            onClick={() => setPicking(true)}
            title="Choose a plan"
          >
            <Icon name="organise" size={12} />
            <span className="truncate">{active.title}</span>
            {plans.length > 1 && <span className="faint num">{plans.length}</span>}
            <Icon name="chevronDown" size={12} />
          </button>
        )}
        <button className="btn btn-sm btn-primary" onClick={() => fileInput.current?.click()}>
          <Icon name="plus" size={12} />
          Import plan
        </button>
        <input
          ref={fileInput}
          type="file"
          accept=".json,application/json"
          hidden
          onChange={(e) => {
            const f = e.target.files?.[0];
            if (f) void importFile(f);
            e.target.value = "";
          }}
        />
      </TopbarActions>

      {importError && (
        <div className="card">
          <div className="card-h">
            <span className="label crit-text">Plan not imported</span>
            <button className="btn btn-ghost btn-sm right" onClick={() => setImportError(null)}>
              Dismiss
            </button>
          </div>
          <div className="card-b">
            <div className="org-pre small">{importError}</div>
          </div>
        </div>
      )}
      {importWarnings.length > 0 && (
        <div className="card">
          <div className="card-h">
            <span className="label warn-text">Imported with {importWarnings.length} warning(s)</span>
            <button className="btn btn-ghost btn-sm right" onClick={() => setImportWarnings([])}>
              Dismiss
            </button>
          </div>
          <div className="card-b">
            <ul className="org-list small">
              {importWarnings.map((w, i) => (
                <li key={i}>{w}</li>
              ))}
            </ul>
          </div>
        </div>
      )}

      {plans.length === 0 || !active ? (
        <>
          {data.roots.map((r) => (
            <div key={r.name} className="card">
              <div className="card-h">
                <span className="label">Root</span>
                <RootChip root={r} />
              </div>
              {r.problem && (
                <div className="card-b">
                  <div className="danger-strip">{r.problem}</div>
                </div>
              )}
            </div>
          ))}
          <EmptyState
            icon="organise"
            title="No plans yet"
            hint="Import a plan file to review it. Nothing moves until you run it."
          />
        </>
      ) : (
        <PlanView key={active.id} planId={active.id} />
      )}

      {picking && active && (
        <PlanPicker
          plans={plans}
          active={active.id}
          onPick={(id) => {
            setPlanId(id);
            setPicking(false);
          }}
          onClose={() => setPicking(false)}
        />
      )}
    </div>
  );
}

function PlanPicker({
  plans,
  active,
  onPick,
  onClose,
}: {
  plans: OrgPlanSummary[];
  active: string;
  onPick: (id: string) => void;
  onClose: () => void;
}) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);
  return (
    <div className="modal-overlay" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="modal wide" role="dialog" aria-label="Plans">
        <div className="modal-h">
          Plans
          <span className="small faint num">{plans.length}</span>
          <button className="btn btn-ghost btn-sm btn-icon right" onClick={onClose} title="Close">
            <Icon name="x" size={13} />
          </button>
        </div>
        <div className="modal-b org-picker">
          {plans.map((p) => (
            <button
              key={p.id}
              className={`org-pick ${p.id === active ? "selected" : ""}`}
              onClick={() => onPick(p.id)}
            >
              <span className="org-pick-title truncate">{p.title}</span>
              <span className="mono small faint truncate">{p.id}</span>
              <span className="org-pick-bar">
                <CountsBar counts={p.counts} total={p.ops} />
              </span>
              <span className="small num muted" style={{ whiteSpace: "nowrap" }}>
                <span className="ok-text">{(p.counts.done ?? 0).toLocaleString()}</span> / {p.ops.toLocaleString()}
                {(p.counts.attention ?? 0) > 0 && <span className="crit-text"> · {p.counts.attention} attention</span>}
              </span>
              <span className="small faint" style={{ whiteSpace: "nowrap" }}>
                {p.running ? "running" : p.importedAt ? `imported ${fmtRelative(p.importedAt)}` : ""}
              </span>
            </button>
          ))}
        </div>
      </div>
    </div>
  );
}

/** The plan's root on one line, with its rules in a hover popup. */
function RootChip({ root }: { root: OrgRoot }) {
  const drives = root.branches.map((b) => b.path.split("/").pop() + (b.mode !== "RW" ? ` (${b.mode})` : ""));
  const list = (xs?: string[]) => (xs && xs.length ? xs.join(" · ") : "—");
  return (
    <Tip
      tip={
        <dl>
          <dt>Path</dt>
          <dd className="mono">{root.path}</dd>
          <dt>{root.merged ? "Drives" : "Folder"}</dt>
          <dd className="mono">{drives.join(" · ")}</dd>
          <dt>Protected</dt>
          <dd className="mono">{list(root.protect)}</dd>
          <dt>Pinned</dt>
          <dd className="mono">{list(root.pin)}</dd>
          <dt>Never a keeper</dt>
          <dd className="mono">{list(root.transient)}</dd>
          <dt>Duplicates go to</dt>
          <dd className="mono">{root.duplicates || "— (no gathering)"}</dd>
        </dl>
      }
    >
      <span className="small muted has-tip" style={{ whiteSpace: "nowrap" }}>
        <span className="mono">{root.name}</span>
        {root.merged ? ` · ${drives.length} drive${drives.length === 1 ? "" : "s"}` : ""}
      </span>
    </Tip>
  );
}

// --- one plan ----------------------------------------------------------------

function PlanView({ planId }: { planId: string }) {
  const toast = useToast();
  const confirm = useConfirm();
  const queryClient = useQueryClient();
  const rev = useOrganiseRev(planId);
  const jobs = useJobs();
  const [batch, setBatch] = useState("");
  const [state, setState] = useState("");
  const [search, setSearch] = useState("");
  const [query, setQuery] = useState("");
  const [offset, setOffset] = useState(0);
  const [rows, setRows] = useState(loadRows);
  const [selOps, setSelOps] = useState<Set<string>>(new Set());
  const [selBatches, setSelBatches] = useState<Set<string>>(new Set());
  const [showJob, setShowJob] = useState(false);
  const [showJournal, setShowJournal] = useState(false);
  const [busy, setBusy] = useState(false);

  // Debounce the search box.
  useEffect(() => {
    const t = setTimeout(() => {
      setQuery(search);
      setOffset(0);
    }, 250);
    return () => clearTimeout(t);
  }, [search]);

  const { data: plan } = useQuery({
    queryKey: ["organise-plan", planId],
    queryFn: () => api<OrgPlanDetail>(`/api/organise/plans/${encodeURIComponent(planId)}`),
  });
  const opsKey = ["organise-ops", planId, batch, state, query, offset, rows];
  const { data: page, isLoading: opsLoading } = useQuery({
    queryKey: opsKey,
    queryFn: () =>
      api<OrgOpsPage>(
        `/api/organise/plans/${encodeURIComponent(planId)}/ops?batch=${encodeURIComponent(batch)}` +
          `&state=${encodeURIComponent(state)}&q=${encodeURIComponent(query)}&offset=${offset}&limit=${rows}`,
      ),
    placeholderData: (prev) => prev,
  });
  useEffect(() => {
    queryClient.invalidateQueries({ queryKey: ["organise-plan", planId] });
    queryClient.invalidateQueries({ queryKey: ["organise-ops", planId] });
    queryClient.invalidateQueries({ queryKey: ["organise-journal", planId] });
  }, [rev, planId, queryClient]);

  const orgJobs = jobs.filter((j) => j.kind.startsWith("organise."));
  const runningAny = orgJobs.find((j) => j.state === "running");
  const planJob: Job | undefined = orgJobs.find((j) => j.target === planId);
  const running = runningAny !== undefined;

  if (!plan) {
    return <Spinner />;
  }
  const blocked = plan.problem || plan.rootInfo?.problem;
  const c = plan.counts;
  const runnable = (c.pending ?? 0) + (c.failed ?? 0) + (c.undone ?? 0);
  const selCount = selOps.size + selBatches.size;

  async function start(verb: "check" | "run" | "undo", sel: Selection, confirmValue?: string) {
    setBusy(true);
    try {
      await api<Job>(`/api/organise/plans/${encodeURIComponent(planId)}/${verb}`, {
        method: "POST",
        body: sel,
        confirm: confirmValue,
      });
      setShowJob(true);
      toast("ok", verb === "check" ? "checking…" : verb === "run" ? "running…" : "undoing…");
    } catch (e) {
      toast("error", e instanceof Error ? e.message : `${verb} failed`);
    } finally {
      setBusy(false);
    }
  }

  function describe(sel: Selection): string {
    if (sel.all) return `all ${plan!.ops} ops in this plan`;
    const parts: string[] = [];
    if (sel.batches?.length) {
      const n = plan!.batches.filter((b) => sel.batches!.includes(b.id)).reduce((a, b) => a + b.ops, 0);
      parts.push(`${sel.batches.length} batch${sel.batches.length > 1 ? "es" : ""} (${n} ops)`);
    }
    if (sel.ops?.length) parts.push(`${sel.ops.length} op${sel.ops.length > 1 ? "s" : ""}`);
    return parts.join(" and ");
  }

  async function run(sel: Selection, single?: OrgOp) {
    // A batch or a selection starts on the click: every op still re-checks
    // its source and can be undone. Run all asks for the plan id, and a
    // single op shows its move first.
    if (!single && !sel.all) {
      await start("run", sel, planId);
      return;
    }
    const ok = await confirm({
      title: single ? `Run ${single.id}` : `Run ${describe(sel)}`,
      target: planId,
      typed: !single,
      danger: false,
      confirmLabel: single ? opVerb(single) : "Run",
      typedNote: "Every move is journaled and can be undone from this page.",
      body: single ? (
        single.kind === "rmdir" ? (
          <>
            <RemovePath path={single.from} />
            <div className="small muted" style={{ marginTop: 8 }}>
              Removes this folder only if it's still the same folder and empty on every drive. The
              system refuses to remove a folder with anything in it, so no file can be removed.
              Undo recreates it.
            </div>
          </>
        ) : (
          <>
            <PathPair from={single.from} to={single.to} />
            <div className="small muted" style={{ marginTop: 8 }}>
              {single.kind === "gather"
                ? "It's compared byte for byte with its keeper first (and its ._ sidecar with the keeper's), and only moves if identical."
                : "It re-checks the source first and refuses if anything changed."}{" "}
              Nothing is overwritten or deleted.
            </div>
          </>
        )
      ) : (
        <>
          Runs {describe(sel)} in plan order. Done ops and ops needing attention are skipped.
          Each op re-checks its source first and refuses if anything changed since the
          plan was made. Nothing is overwritten or deleted. The run stops if an op needs
          attention.
        </>
      ),
    });
    if (ok) await start("run", sel, planId);
  }

  async function undo(sel: Selection, single?: OrgOp) {
    const ok = await confirm({
      title: single ? `Undo ${single.id}` : `Undo ${describe(sel)}`,
      target: planId,
      typed: !single,
      danger: false,
      confirmLabel: "Undo",
      typedNote: "Undo moves things back; it can be run again afterwards.",
      body: single ? (
        single.kind === "rmdir" ? (
          <>
            <div className="org-path mono">{single.from}</div>
            <div className="small muted" style={{ marginTop: 8 }}>
              Recreates the folder with its permissions and owner. Its parent folder must be there:
              undo the op that removed it first.
            </div>
          </>
        ) : (
          <>
            <PathPair from={single.to} to={single.from} />
            <div className="small muted" style={{ marginTop: 8 }}>
              Moves it back, if it's unchanged and its old place is still free.
            </div>
          </>
        )
      ) : (
        <>
          Moves {describe(sel)} back where they were, last first. Only done ops are
          touched; an op is skipped if something has taken its old place.
        </>
      ),
    });
    if (ok) await start("undo", sel, planId);
  }

  async function recover(op: OrgOp) {
    const ok = await confirm({
      title: `Recover ${op.id}`,
      target: op.id,
      danger: false,
      confirmLabel: "Recover",
      body: (
        <>
          <div className="small muted">{op.msg}</div>
          <div style={{ marginTop: 8 }}>
            Looks at the drives to see which steps of the interrupted run actually happened,
            and reverses exactly those. Nothing is deleted.
          </div>
        </>
      ),
    });
    if (!ok) return;
    setBusy(true);
    try {
      await api(`/api/organise/plans/${encodeURIComponent(planId)}/op/recover`, {
        method: "POST",
        body: { op: op.id },
        confirm: op.id,
      });
      setShowJob(true);
    } catch (e) {
      toast("error", e instanceof Error ? e.message : "recover failed");
    } finally {
      setBusy(false);
    }
  }

  async function resolve(op: OrgOp) {
    const ok = await confirm({
      title: `Mark ${op.id} resolved`,
      target: op.id,
      typed: true,
      confirmLabel: "Mark resolved",
      typedNote: "This only changes the op's status; nothing on the drives moves.",
      body: (
        <>
          Only do this after checking the drives by hand: the op is marked not done, so it
          can be run again (it will refuse if its source has gone).
        </>
      ),
    });
    if (!ok) return;
    try {
      await api(`/api/organise/plans/${encodeURIComponent(planId)}/op/resolve`, {
        method: "POST",
        body: { op: op.id },
        confirm: op.id,
      });
      toast("ok", `${op.id} marked resolved`);
    } catch (e) {
      toast("error", e instanceof Error ? e.message : "failed");
    }
  }

  async function remove() {
    const ok = await confirm({
      title: `Delete plan ${planId}`,
      target: planId,
      typed: true,
      confirmLabel: "Delete",
      typedNote: "The plan file and its journal are kept in the panel's data folder (.trash).",
      body: <>Removes this plan from the list. Only possible while none of its ops are done.</>,
    });
    if (!ok) return;
    try {
      await api(`/api/organise/plans/${encodeURIComponent(planId)}`, { method: "DELETE", confirm: planId });
      toast("ok", `deleted ${planId}`);
      queryClient.invalidateQueries({ queryKey: ["organise"] });
    } catch (e) {
      toast("error", e instanceof Error ? e.message : "delete failed");
    }
  }

  const selection: Selection = { ops: [...selOps], batches: [...selBatches] };
  const disabled = busy || running || !!blocked;
  const root = plan.rootInfo;
  const dupDir = plan.duplicatesDir || root?.duplicates;

  return (
    <>
      <div className="card">
        <div className="card-h wrap" style={{ gap: 10 }}>
          <span className="org-plan-title truncate">{plan.title}</span>
          <span className="small faint mono">{plan.id}</span>
          {blocked ? (
            <Tip tip={blocked}>
              <span className="badge crit">runs blocked</span>
            </Tip>
          ) : running ? (
            <span className="badge accent">
              <Spinner size={10} /> running
            </span>
          ) : (
            <span className="badge ok">ready</span>
          )}
          <div className="row right" style={{ gap: 6 }}>
            <Tip tip="Checks every op against the drives now. Nothing moves.">
              <button
                className="btn btn-sm"
                disabled={busy || running || !!plan.problem}
                onClick={() => void start("check", { all: true })}
              >
                <Icon name="check" size={12} />
                Check all
              </button>
            </Tip>
            <Tip tip="Runs every op that isn't done, in plan order. Asks you to type the plan id first. Each op re-checks its source and stops the run if anything changed.">
              <button className="btn btn-sm btn-primary" disabled={disabled || runnable === 0} onClick={() => void run({ all: true })}>
                <Icon name="play" size={12} />
                Run all
              </button>
            </Tip>
            <Tip tip="Moves every done op back where it was, last first.">
              <button className="btn btn-sm" disabled={busy || running || !(c.done ?? 0)} onClick={() => void undo({ all: true })}>
                <Icon name="restart" size={12} />
                Undo all
              </button>
            </Tip>
            <Tip tip="Removes the plan from this list (its files are kept in the panel's data folder). Only while none of its ops are done.">
              <button
                className="btn btn-sm btn-ghost btn-icon crit-text"
                aria-label="Delete plan"
                disabled={busy || running || (c.done ?? 0) > 0 || (c.attention ?? 0) > 0}
                onClick={() => void remove()}
              >
                <Icon name="trash" size={12} />
              </button>
            </Tip>
          </div>
        </div>
        <div className="card-b org-plan-body">
          <div className="org-stats">
            <Stat label="Ops" value={plan.ops} unit={plan.bytes > 0 ? fmtBytes(plan.bytes) : undefined} />
            <Stat label="Done" value={c.done ?? 0} unit={plan.bytesDone > 0 ? fmtBytes(plan.bytesDone) : undefined} tone="ok" />
            <Stat label="Pending" value={(c.pending ?? 0) + (c.undone ?? 0)} unit={c.undone ? `${c.undone} undone` : undefined} />
            <Stat label="Refused" value={c.failed ?? 0} tone={c.failed ? "warn" : undefined} />
            <Stat label="Attention" value={c.attention ?? 0} tone={c.attention ? "crit" : undefined} />
            <div className="org-meta">
              {root && <RootChip root={root} />}
              <Tip
                tip={
                  <dl>
                    <dt>Made by</dt>
                    <dd>{plan.createdBy || "unknown"}</dd>
                    <dt>Made</dt>
                    <dd>{plan.createdAt || "—"}</dd>
                    <dt>Imported</dt>
                    <dd>
                      {plan.importedAt ? fmtDateTime(plan.importedAt) : "—"}
                      {plan.importedBy ? ` from ${plan.importedBy}` : ""}
                    </dd>
                  </dl>
                }
              >
                <span className="small faint has-tip" style={{ whiteSpace: "nowrap" }}>
                  {plan.createdAt ? plan.createdAt.slice(0, 10) : "made —"}
                  {plan.importedAt ? ` · imported ${fmtRelative(plan.importedAt)}` : ""}
                </span>
              </Tip>
            </div>
          </div>
          <CountsBar counts={c} total={plan.ops} />
          {(plan.notes || dupDir) && (
            <details className="org-about">
              <summary>
                <Icon name="chevronRight" size={12} className="org-caret" />
                About this plan
              </summary>
              <div className="small muted org-about-b">
                {plan.notes && <p>{plan.notes}</p>}
                {dupDir && (
                  <p>
                    Duplicates are gathered into <span className="mono">{dupDir}</span>, never
                    deleted. Empty it yourself once you're sure.
                  </p>
                )}
              </div>
            </details>
          )}
          {plan.warnings.length > 0 && (
            <details className="org-about">
              <summary className="warn-text">
                <Icon name="chevronRight" size={12} className="org-caret" />
                {plan.warnings.length} warning{plan.warnings.length > 1 ? "s" : ""} from the import
              </summary>
              <ul className="org-list small">
                {plan.warnings.map((w, i) => (
                  <li key={i}>{w}</li>
                ))}
              </ul>
            </details>
          )}
          {blocked && <div className="danger-strip">Runs are blocked: {blocked}</div>}
          {planJob && (
            <JobPanel
              job={planJob}
              expanded={showJob || planJob.state === "running"}
              onToggle={() => setShowJob(!showJob)}
            />
          )}
          {runningAny && runningAny.target !== planId && (
            <div className="small warn-text">
              Another plan is running ({runningAny.target}); actions here wait until it's done.
            </div>
          )}
        </div>
      </div>

      <BatchesCard
        plan={plan}
        active={batch}
        selected={selBatches}
        disabled={disabled}
        onFilter={(id) => {
          setBatch(id === batch ? "" : id);
          setOffset(0);
        }}
        onToggle={(id) => {
          const n = new Set(selBatches);
          if (n.has(id)) n.delete(id);
          else n.add(id);
          setSelBatches(n);
        }}
        onRun={(b) => void run({ batches: [b.id] })}
        onUndo={(b) => void undo({ batches: [b.id] })}
        onCheck={(b) => void start("check", { batches: [b.id] })}
        busy={busy || running}
      />

      <div className="card">
        <div className="card-h wrap" style={{ gap: 8 }}>
          <span className="label">Ops</span>
          <div className="seg" role="tablist" aria-label="filter by state">
            {[
              ["", "all", plan.ops],
              ["pending", "pending", c.pending],
              ["done", "done", c.done],
              ["failed", "refused", c.failed],
              ["attention", "attention", c.attention],
              ["undone", "undone", c.undone],
              ["blocked", "blocked by check", undefined],
            ].map(([key, label, n]) => (
              <button
                key={String(key)}
                role="tab"
                aria-selected={state === key}
                className={state === key ? "selected" : ""}
                onClick={() => {
                  setState(String(key));
                  setOffset(0);
                }}
              >
                {label}
                {n !== undefined && <span className="faint num">{Number(n ?? 0).toLocaleString()}</span>}
              </button>
            ))}
          </div>
          <input
            className="input input-sm"
            style={{ width: 230 }}
            placeholder="Filter by path, id or note…"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            spellCheck={false}
          />
          {batch && (
            <button className="btn btn-sm btn-ghost" onClick={() => setBatch("")} title="Show every batch">
              batch: <span className="mono">{batch}</span>
              <Icon name="x" size={11} />
            </button>
          )}
          <div className="row right small muted" style={{ gap: 6 }}>
            {opsLoading && <Spinner size={12} />}
            <label className="row" style={{ gap: 5 }}>
              Rows
              <select
                className="select select-sm"
                value={rows}
                onChange={(e) => {
                  const n = Number(e.target.value);
                  setRows(n);
                  setOffset(0);
                  try {
                    window.localStorage.setItem(ROWS_KEY, String(n));
                  } catch {
                    /* per-browser convenience only */
                  }
                }}
              >
                {ROW_CHOICES.map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </label>
            {page && page.total > 0 && (
              <>
                <span className="num" style={{ whiteSpace: "nowrap" }}>
                  {(offset + 1).toLocaleString()}–{Math.min(offset + rows, page.total).toLocaleString()} of{" "}
                  {page.total.toLocaleString()}
                </span>
                <button className="btn btn-sm btn-ghost btn-icon" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - rows))} title="Previous page">
                  <Icon name="chevronRight" size={12} className="flip" />
                </button>
                <button className="btn btn-sm btn-ghost btn-icon" disabled={offset + rows >= page.total} onClick={() => setOffset(offset + rows)} title="Next page">
                  <Icon name="chevronRight" size={12} />
                </button>
              </>
            )}
          </div>
        </div>
        <div className="card-b flush">
          <div className="table-scroll">
            <table className="table org-table org-ops">
              <thead>
                <tr>
                  <th style={{ width: 28 }}>
                    <input
                      type="checkbox"
                      aria-label="select this page"
                      checked={!!page?.ops.length && page.ops.every((o) => selOps.has(o.id))}
                      onChange={(e) => {
                        const n = new Set(selOps);
                        for (const o of page?.ops ?? []) {
                          if (e.target.checked) n.add(o.id);
                          else n.delete(o.id);
                        }
                        setSelOps(n);
                      }}
                    />
                  </th>
                  <th style={{ width: 104 }}>State</th>
                  <th className="grow">Move</th>
                  <th className="r">Size</th>
                  <th>Detail</th>
                  <th className="r">Actions</th>
                </tr>
              </thead>
              <tbody>
                {(page?.ops ?? []).map((op) => (
                  <OpRow
                    key={op.id}
                    op={op}
                    dupDir={dupDir}
                    selected={selOps.has(op.id)}
                    disabled={disabled}
                    busy={busy || running}
                    onSelect={() => {
                      const n = new Set(selOps);
                      if (n.has(op.id)) n.delete(op.id);
                      else n.add(op.id);
                      setSelOps(n);
                    }}
                    onRun={() => void run({ ops: [op.id] }, op)}
                    onUndo={() => void undo({ ops: [op.id] }, op)}
                    onRecover={() => void recover(op)}
                    onResolve={() => void resolve(op)}
                  />
                ))}
                {page && page.ops.length === 0 && (
                  <tr>
                    <td colSpan={6} className="small faint">
                      No ops match.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </div>
        {selCount > 0 && (
          <div className="org-selbar">
            <span className="small">
              <strong className="num">{selOps.size}</strong> op{selOps.size === 1 ? "" : "s"}
              {selBatches.size > 0 && (
                <>
                  {" "}and <strong className="num">{selBatches.size}</strong> batch{selBatches.size === 1 ? "" : "es"}
                </>
              )}{" "}
              selected
            </span>
            <div className="row right" style={{ gap: 6 }}>
              <button className="btn btn-sm" disabled={busy || running || !!plan.problem} onClick={() => void start("check", selection)}>
                Check
              </button>
              <button className="btn btn-sm btn-primary" disabled={disabled} onClick={() => void run(selection)}>
                Run selected
              </button>
              <button className="btn btn-sm" disabled={busy || running} onClick={() => void undo(selection)}>
                Undo selected
              </button>
              <button
                className="btn btn-sm btn-ghost"
                onClick={() => {
                  setSelOps(new Set());
                  setSelBatches(new Set());
                }}
              >
                Clear
              </button>
            </div>
          </div>
        )}
      </div>

      <div className="card">
        <div className="card-h">
          <button className="btn btn-ghost btn-sm" onClick={() => setShowJournal(!showJournal)}>
            <Icon name={showJournal ? "chevronDown" : "chevronRight"} size={13} />
            <span className="label">Journal</span>
          </button>
        </div>
        {showJournal && <Journal planId={planId} />}
      </div>
    </>
  );
}

function Stat({
  label,
  value,
  unit,
  tone,
}: {
  label: string;
  value: number;
  unit?: string;
  tone?: "ok" | "warn" | "crit";
}) {
  return (
    <div className="stat">
      <span className="label">{label}</span>
      <span className={`v ${tone && value > 0 ? `${tone}-text` : ""}`} style={{ fontSize: 16 }}>
        {value.toLocaleString()}
        {unit && <span className="unit">{unit}</span>}
      </span>
    </div>
  );
}

const SEGMENTS: [OrgOpState, string][] = [
  ["done", "var(--ok)"],
  ["running", "var(--accent)"],
  ["failed", "var(--warn)"],
  ["attention", "var(--crit)"],
];

function CountsBar({ counts, total }: { counts: Partial<Record<OrgOpState, number>>; total: number }) {
  if (total === 0) return null;
  const rest = total - SEGMENTS.reduce((a, [k]) => a + (counts[k] ?? 0), 0);
  return (
    <div className="segbar" style={{ height: 8 }} aria-label="progress">
      {SEGMENTS.map(([k, color]) =>
        counts[k] ? <i key={k} style={{ flexGrow: counts[k], background: color }} title={`${counts[k]} ${k}`} /> : null,
      )}
      {rest > 0 && <i style={{ flexGrow: rest, background: "var(--surface-3)" }} title={`${rest} not done`} />}
    </div>
  );
}

function BatchesCard({
  plan,
  active,
  selected,
  disabled,
  busy,
  onFilter,
  onToggle,
  onRun,
  onUndo,
  onCheck,
}: {
  plan: OrgPlanDetail;
  active: string;
  selected: Set<string>;
  disabled: boolean;
  busy: boolean;
  onFilter: (id: string) => void;
  onToggle: (id: string) => void;
  onRun: (b: OrgBatch) => void;
  onUndo: (b: OrgBatch) => void;
  onCheck: (b: OrgBatch) => void;
}) {
  return (
    <div className="card">
      <div className="card-h">
        <span className="label">Batches</span>
        <span className="small faint num">{plan.batches.length}</span>
      </div>
      <div className="card-b flush">
        <div className="table-scroll">
          <table className="table org-table org-batches">
            <thead>
              <tr>
                <th style={{ width: 28 }} />
                <th className="grow">Batch</th>
                <th className="r">Ops</th>
                <th style={{ width: 160 }}>Progress</th>
                <th className="r">Size</th>
                <th className="r">Actions</th>
              </tr>
            </thead>
            <tbody>
              {plan.batches.map((b) => {
                const runnable = (b.counts.pending ?? 0) + (b.counts.failed ?? 0) + (b.counts.undone ?? 0);
                const gathers = b.kinds.gather ?? 0;
                const removes = b.kinds.rmdir ?? 0;
                return (
                  <tr key={b.id} className={active === b.id ? "org-active" : undefined}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`select batch ${b.id}`}
                        checked={selected.has(b.id)}
                        onChange={() => onToggle(b.id)}
                      />
                    </td>
                    <td className="grow" style={{ cursor: "pointer" }} onClick={() => onFilter(b.id)}>
                      <Tip
                        block
                        tip={
                          <>
                            <p className="mono">{b.id}</p>
                            {(gathers > 0 || removes > 0) && (
                              <p>
                                {[
                                  gathers ? `${gathers.toLocaleString()} duplicate${gathers > 1 ? "s" : ""}` : "",
                                  removes ? `${removes.toLocaleString()} empty folder${removes > 1 ? "s" : ""}` : "",
                                ]
                                  .filter(Boolean)
                                  .join(" · ")}
                              </p>
                            )}
                            {b.notes && <p>{b.notes}</p>}
                            <p className="k">{active === b.id ? "Click to show every batch's ops." : "Click to list just this batch's ops."}</p>
                          </>
                        }
                      >
                        <span className="truncate" style={{ fontWeight: 550 }}>
                          {b.title}
                        </span>
                      </Tip>
                    </td>
                    <td className="r num">
                      <span className="ok-text">{(b.counts.done ?? 0).toLocaleString()}</span>
                      <span className="faint"> / {b.ops.toLocaleString()}</span>
                      {b.counts.failed ? <span className="warn-text"> · {b.counts.failed} refused</span> : null}
                      {b.counts.attention ? <span className="crit-text"> · {b.counts.attention} attention</span> : null}
                    </td>
                    <td>
                      <CountsBar counts={b.counts} total={b.ops} />
                    </td>
                    <td className="r num small muted">{b.bytes > 0 ? fmtBytes(b.bytes) : "—"}</td>
                    <td className="r">
                      <div className="row" style={{ justifyContent: "flex-end", gap: 4 }}>
                        <Tip tip="Checks this batch's ops against the drives now. Nothing moves.">
                          <button className="btn btn-sm btn-ghost" disabled={busy} onClick={() => onCheck(b)}>
                            Check
                          </button>
                        </Tip>
                        <Tip tip="Runs this batch's ops that aren't done, in order. Each re-checks its source first and every move can be undone.">
                          <button className="btn btn-sm" disabled={disabled || runnable === 0} onClick={() => onRun(b)}>
                            Run
                          </button>
                        </Tip>
                        <Tip tip="Moves this batch's done ops back, last first.">
                          <button className="btn btn-sm btn-ghost" disabled={busy || !(b.counts.done ?? 0)} onClick={() => onUndo(b)}>
                            Undo
                          </button>
                        </Tip>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
}

function StateBadge({ state }: { state: OrgOpState }) {
  switch (state) {
    case "done":
      return <span className="badge ok">done</span>;
    case "running":
      return (
        <span className="badge accent">
          <Spinner size={10} /> running
        </span>
      );
    case "failed":
      return <span className="badge warn">refused</span>;
    case "attention":
      return (
        <span className="badge crit">
          <Icon name="warning" size={11} /> attention
        </span>
      );
    case "undone":
      return <span className="badge neutral">undone</span>;
    case "unknown":
      return (
        <span className="badge crit" title="The plan's journal can't be read">
          unknown
        </span>
      );
    default:
      return <span className="badge neutral">pending</span>;
  }
}

/** Splits two paths into their shared folder and the parts that differ. */
function splitCommon(a: string, b: string): [string, string, string] {
  const as = a.split("/");
  const bs = b.split("/");
  let i = 0;
  while (i < as.length - 1 && i < bs.length - 1 && as[i] === bs[i]) i++;
  return [as.slice(0, i).join("/"), as.slice(i).join("/"), bs.slice(i).join("/")];
}

function opVerb(op: OrgOp): string {
  return op.kind === "gather" ? "Gather" : op.kind === "rmdir" ? "Remove" : "Move";
}

/** An rmdir op's folder: its parent faint, then the folder to remove. */
function RemovePath({ path }: { path: string }) {
  const i = path.lastIndexOf("/");
  return (
    <div className="org-path mono">
      {i > 0 && <div className="faint">{path.slice(0, i)}/</div>}
      <div>
        <span>{path.slice(i + 1)}</span>
        <span className="faint"> · remove if empty</span>
      </div>
    </div>
  );
}

function PathPair({ from, to }: { from: string; to: string }) {
  const [common, a, b] = splitCommon(from, to);
  return (
    <div className="org-path mono">
      {common && <div className="faint">{common}/</div>}
      <div>
        <span>{a}</span>
      </div>
      <div>
        <span className="faint">→ </span>
        <span className="org-to">{b}</span>
      </div>
    </div>
  );
}

/** What each op action does, for its hover popup. */
function actionTip(op: OrgOp, verb: "run" | "undo" | "recover" | "resolve", dupDir?: string): string {
  switch (verb) {
    case "run":
      if (op.kind === "gather") {
        return `Moves this duplicate into ${dupDir || "the duplicates folder"} after comparing it byte for byte with the copy that stays. Only moves if they're identical.`;
      }
      if (op.kind === "rmdir") {
        return "Removes this folder if it's still empty on every drive. The system refuses to remove a folder with anything in it. Undo recreates it.";
      }
      return "Renames it to the new place, on the drive it's already on. Re-checks the source first and refuses if anything changed. Nothing is overwritten.";
    case "undo":
      return op.kind === "rmdir"
        ? "Recreates the folder with its permissions and owner."
        : "Moves it back, if it's unchanged and its old place is still free.";
    case "recover":
      return "An earlier run stopped part-way. Looks at the drives to see which steps happened and reverses exactly those.";
    case "resolve":
      return "Only after checking the drives by hand: marks the op not done so it can run again. Nothing on the drives moves.";
  }
}

function kindLabel(op: OrgOp): string {
  return op.kind === "gather" ? "duplicate" : op.kind === "rmdir" ? "empty folder" : op.type === "dir" ? "folder" : "file";
}

/** Everything about an op that doesn't fit on its two lines. */
function OpDetails({ op, dupDir }: { op: OrgOp; dupDir?: string }) {
  return (
    <dl>
      <dt>Op</dt>
      <dd className="mono">{op.id}</dd>
      <dt>Kind</dt>
      <dd>{kindLabel(op)}</dd>
      <dt>{op.kind === "rmdir" ? "Folder" : "From"}</dt>
      <dd className="mono">{op.from}</dd>
      {op.kind !== "rmdir" && (
        <>
          <dt>To</dt>
          <dd className="mono">{op.to}</dd>
        </>
      )}
      {op.keeper && (
        <>
          <dt>Keeps</dt>
          <dd>
            <span className="mono">{op.keeper}</span>
            <div className="k">
              compared byte for byte
              {op.with?.length ? (op.sidecar === "move" ? "; sidecar moves even if it differs" : "; sidecar must match too") : ""}
            </div>
          </dd>
        </>
      )}
      {op.with?.length ? (
        <>
          <dt>Sidecars</dt>
          <dd className="mono">
            {op.with.map((w) => (
              <div key={w.from}>{w.from.split("/").pop()}</div>
            ))}
          </dd>
        </>
      ) : null}
      {op.kind === "gather" && dupDir && !op.keeper && (
        <>
          <dt>Into</dt>
          <dd className="mono">{dupDir}</dd>
        </>
      )}
      {op.note && (
        <>
          <dt>Note</dt>
          <dd>{op.note}</dd>
        </>
      )}
    </dl>
  );
}

function OpRow({
  op,
  dupDir,
  selected,
  disabled,
  busy,
  onSelect,
  onRun,
  onUndo,
  onRecover,
  onResolve,
}: {
  op: OrgOp;
  dupDir?: string;
  selected: boolean;
  disabled: boolean;
  busy: boolean;
  onSelect: () => void;
  onRun: () => void;
  onUndo: () => void;
  onRecover: () => void;
  onResolve: () => void;
}) {
  const runnable = op.state === "pending" || op.state === "failed" || op.state === "undone";
  let detail: ReactNode = null;
  let detailTip = "";
  if (op.msg && op.state !== "pending") {
    detailTip = op.msg;
    detail = (
      <span className={op.state === "failed" ? "warn-text" : op.state === "attention" ? "crit-text" : "muted"}>
        {op.msg}
      </span>
    );
  } else if (op.check) {
    if (op.check.ok) {
      detailTip = `Checked ${fmtTime(op.check.ts)}: ${op.check.steps} step${op.check.steps === 1 ? "" : "s"} on ${op.check.drives} drive${op.check.drives === 1 ? "" : "s"}.`;
      detail = <span className="ok-text">ready</span>;
    } else {
      detailTip = `Checked ${fmtTime(op.check.ts)}: ${op.check.msg ?? "blocked"}`;
      detail = <span className="warn-text">blocked: {op.check.msg}</span>;
    }
  }
  const [common, a, b] = op.kind === "rmdir" ? ["", op.from, ""] : splitCommon(op.from, op.to);
  return (
    <tr className={selected ? "org-active" : undefined}>
      <td>
        <input type="checkbox" aria-label={`select ${op.id}`} checked={selected} onChange={onSelect} />
      </td>
      <td>
        <StateBadge state={op.state} />
        <div className="small faint org-line">{kindLabel(op)}</div>
      </td>
      <td className="grow">
        <Tip block tip={<OpDetails op={op} dupDir={dupDir} />}>
          <div className="org-move mono">
            <div className="trunc-start">
              <bdi>
                {common && <span className="faint">{common}/</span>}
                {a}
              </bdi>
            </div>
            <div className="trunc-start">
              <bdi>
                {op.kind === "rmdir" ? (
                  <span className="faint">remove if empty</span>
                ) : (
                  <>
                    <span className="faint">→ </span>
                    <span className="org-to">{b}</span>
                  </>
                )}
                {op.with?.length ? <span className="faint"> +{op.with.length} sidecar{op.with.length > 1 ? "s" : ""}</span> : null}
              </bdi>
            </div>
          </div>
        </Tip>
      </td>
      <td className="r num small muted">{op.bytes >= 0 ? fmtBytes(op.bytes) : "—"}</td>
      <td className="small org-detail">
        {detail && (
          <Tip block tip={detailTip}>
            <span className="truncate">{detail}</span>
          </Tip>
        )}
      </td>
      <td className="r">
        <div className="row" style={{ justifyContent: "flex-end", gap: 4 }}>
          {runnable && (
            <Tip tip={actionTip(op, "run", dupDir)}>
              <button className="btn btn-sm" disabled={disabled} onClick={onRun}>
                {opVerb(op)}
              </button>
            </Tip>
          )}
          {op.canUndo && (
            <Tip tip={actionTip(op, "undo")}>
              <button className="btn btn-sm btn-ghost" disabled={busy} onClick={onUndo}>
                Undo
              </button>
            </Tip>
          )}
          {op.state === "attention" && (
            <>
              <Tip tip={actionTip(op, "recover")}>
                <button className="btn btn-sm btn-primary" disabled={busy} onClick={onRecover}>
                  Recover
                </button>
              </Tip>
              <Tip tip={actionTip(op, "resolve")}>
                <button className="btn btn-sm btn-ghost" disabled={busy} onClick={onResolve}>
                  Resolved…
                </button>
              </Tip>
            </>
          )}
        </div>
      </td>
    </tr>
  );
}

function describeRecord(r: OrgRecord): string {
  const step = r.step;
  const stepText = step
    ? step.action === "rename"
      ? `rename ${step.from} → ${step.to}`
      : step.action === "prune"
        ? `remove empty folder ${step.path}`
        : `${step.action} ${step.path}`
    : "";
  const drive = step ? ` [${step.branch.split("/").pop()}]` : "";
  switch (r.type) {
    case "import":
      return `plan imported${r.by ? ` from ${r.by}` : ""}${r.msg ? ` (${r.msg.slice(0, 19)}…)` : ""}`;
    case "begin":
      return `${r.mode} started${r.by ? ` from ${r.by}` : ""}`;
    case "do":
      return `${r.undo ? "reverse: " : ""}${stepText}${drive}`;
    case "did":
      return r.msg ? `step ${r.n}: ${r.msg}` : `step ${r.n} done`;
    case "fail":
      return `step ${r.n} failed: ${r.msg}`;
    case "end":
      return `→ ${r.state}${r.msg ? `: ${r.msg}` : ""}`;
    case "refused":
      return `${r.mode} refused: ${r.msg}`;
    case "resolve":
      return `marked resolved${r.by ? ` from ${r.by}` : ""}`;
    default:
      return r.msg ?? "";
  }
}

function Journal({ planId }: { planId: string }) {
  const { data } = useQuery({
    queryKey: ["organise-journal", planId],
    queryFn: () =>
      api<{ records: OrgRecord[]; total: number }>(
        `/api/organise/plans/${encodeURIComponent(planId)}/journal?limit=150`,
      ),
  });
  const rows = useMemo(() => data?.records ?? [], [data]);
  if (!data) return <div className="card-b"><Spinner /></div>;
  return (
    <div className="card-b flush">
      <div className="table-scroll" style={{ maxHeight: 360, overflowY: "auto" }}>
        <table className="table">
          <tbody>
            {rows.map((r) => (
              <tr key={r.seq}>
                <td className="num small faint" style={{ width: 150 }} title={fmtDateTime(r.ts)}>
                  {fmtDateTime(r.ts)}
                </td>
                <td className="mono small" style={{ width: 160 }}>
                  {r.op ?? ""}
                </td>
                <td className="small">
                  <span
                    className={
                      r.type === "fail" || (r.type === "end" && r.state === "attention")
                        ? "crit-text"
                        : r.type === "refused" || (r.type === "end" && r.state === "failed")
                          ? "warn-text"
                          : r.type === "end" && (r.state === "done" || r.state === "undone")
                            ? "ok-text"
                            : r.type === "did"
                              ? "faint"
                              : undefined
                    }
                  >
                    {describeRecord(r)}
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {data.total > rows.length && (
        <div className="small faint" style={{ padding: "6px 12px" }}>
          Latest {rows.length.toLocaleString()} of {data.total.toLocaleString()} records
        </div>
      )}
    </div>
  );
}
