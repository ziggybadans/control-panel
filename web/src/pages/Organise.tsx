// Organise: review and run plans of moves over the storage pool.
//
// A plan is written elsewhere (by a planning session with read-only access)
// and imported here. Nothing moves until it's run from this page. Each op is
// a no-overwrite rename that re-checks its source first; every step is
// journaled, finished ops can be undone, and interrupted ones recovered.
// Runs, undos and deletes confirm server-side with the plan id (the page
// sends it; Run all, undos and deletes have the user type it first).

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
import { useToast } from "../ui/Toast";
import { JobPanel } from "./Storage";

const PAGE = 200;

type Selection = { all?: boolean; batches?: string[]; ops?: string[] };

export function OrganisePage() {
  const [showArchived, setShowArchived] = useState(false);
  const [planId, setPlanId] = useState<string | null>(null);
  const [importError, setImportError] = useState<string | null>(null);
  const [importWarnings, setImportWarnings] = useState<string[]>([]);
  const fileInput = useRef<HTMLInputElement>(null);
  const toast = useToast();
  const queryClient = useQueryClient();
  const anyRev = useOrganiseRev("*");

  const { data } = useQuery({
    queryKey: ["organise", showArchived],
    queryFn: () => api<OrgOverview>(`/api/organise${showArchived ? "?archived=1" : ""}`),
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
              (name, path, and the <span className="mono">protect</span> /{" "}
              <span className="mono">pin</span> lists) and restart the panel.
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
        <label className="row small muted" style={{ gap: 6, cursor: "pointer" }}>
          <input
            type="checkbox"
            checked={showArchived}
            onChange={(e) => setShowArchived(e.target.checked)}
          />
          Show archived
        </label>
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

      {data.roots.map((r) => (
        <RootStrip key={r.name} root={r} />
      ))}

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
        <EmptyState
          icon="organise"
          title="No plans yet"
          hint={
            <>
              A planning session with read-only access surveys the pool and writes a plan
              file. Import it here to review it. Nothing moves until you run it.
            </>
          }
        />
      ) : (
        <>
          {plans.length > 1 && (
            <div className="choice-row wrap" role="tablist" aria-label="plans">
              {plans.map((p) => (
                <button
                  key={p.id}
                  role="tab"
                  aria-selected={p.id === active.id}
                  className={`choice ${p.id === active.id ? "selected" : ""}`}
                  onClick={() => setPlanId(p.id)}
                  title={p.id}
                >
                  {p.title}
                  <span className="faint num" style={{ marginLeft: 6 }}>
                    {p.counts.done ?? 0}/{p.ops}
                  </span>
                  {p.archived && <span className="faint"> · archived</span>}
                </button>
              ))}
            </div>
          )}
          <PlanView key={active.id} planId={active.id} />
        </>
      )}

      <p className="page-note">
        Every op is a rename that refuses to overwrite anything, done on the drive the
        files are already on, so no data is copied. Before it moves, each op checks its
        source is exactly what the plan saw, and refuses if anything changed. Duplicates
        are only gathered after a byte-for-byte comparison with the copy that stays.
        Nothing is ever deleted. Each step is journaled before it happens, finished ops
        can be undone, and an interrupted op can be recovered.
      </p>
    </div>
  );
}

function RootStrip({ root }: { root: OrgRoot }) {
  return (
    <div className="card">
      <div className="card-b row wrap" style={{ gap: 18 }}>
        <div className="stat">
          <span className="label">Root</span>
          <span className="v" style={{ fontSize: 15 }}>
            {root.name} <span className="unit mono">{root.path}</span>
          </span>
        </div>
        <div className="stat">
          <span className="label">{root.merged ? "Drives" : "Folder"}</span>
          <span className="v small mono" style={{ fontSize: 12, fontWeight: 500 }}>
            {root.branches.map((b) => b.path.split("/").pop() + (b.mode !== "RW" ? ` (${b.mode})` : "")).join(" · ")}
          </span>
        </div>
        <div className="stat">
          <span className="label">Protected</span>
          <span className="v small mono" style={{ fontSize: 12, fontWeight: 500 }}>
            {root.protect.length ? root.protect.join(" · ") : "—"}
          </span>
        </div>
        <div className="stat">
          <span className="label">Duplicates go to</span>
          <span className="v small mono" style={{ fontSize: 12, fontWeight: 500 }}>
            {root.duplicates || "— (no gathering)"}
          </span>
        </div>
        <div className="stat">
          <span className="label">Never a keeper</span>
          <span className="v small mono" style={{ fontSize: 12, fontWeight: 500 }}>
            {root.transient?.length ? root.transient.join(" · ") : "—"}
          </span>
        </div>
        <div className="stat">
          <span className="label">Pinned</span>
          <span className="v small mono" style={{ fontSize: 12, fontWeight: 500 }}>
            {root.pin.length ? root.pin.join(" · ") : "—"}
          </span>
        </div>
        <div className="stat right">
          <span className="label">Status</span>
          <span className="v" style={{ fontSize: 15 }}>
            {root.problem ? (
              <span className="badge crit" title={root.problem}>
                runs blocked
              </span>
            ) : (
              <span className="badge ok">ready</span>
            )}
          </span>
        </div>
      </div>
      {root.problem && (
        <div className="card-b" style={{ paddingTop: 0 }}>
          <div className="danger-strip">{root.problem}</div>
        </div>
      )}
    </div>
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
  const opsKey = ["organise-ops", planId, batch, state, query, offset];
  const { data: page, isLoading: opsLoading } = useQuery({
    queryKey: opsKey,
    queryFn: () =>
      api<OrgOpsPage>(
        `/api/organise/plans/${encodeURIComponent(planId)}/ops?batch=${encodeURIComponent(batch)}` +
          `&state=${encodeURIComponent(state)}&q=${encodeURIComponent(query)}&offset=${offset}&limit=${PAGE}`,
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

  async function archive(archived: boolean) {
    try {
      await api(`/api/organise/plans/${encodeURIComponent(planId)}/archive`, {
        method: "POST",
        body: { archived },
      });
      queryClient.invalidateQueries({ queryKey: ["organise"] });
      queryClient.invalidateQueries({ queryKey: ["organise-plan", planId] });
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

  return (
    <>
      <div className="card">
        <div className="card-h wrap" style={{ gap: 10 }}>
          <span className="label">{plan.title}</span>
          <span className="small faint mono">{plan.id}</span>
          {plan.archived && <span className="badge neutral">archived</span>}
          <div className="row right" style={{ gap: 6 }}>
            <button
              className="btn btn-sm"
              disabled={busy || running || !!plan.problem}
              onClick={() => void start("check", { all: true })}
              title="Check every op against the drives now. Changes nothing."
            >
              <Icon name="check" size={12} />
              Check all
            </button>
            <button className="btn btn-sm btn-primary" disabled={disabled || runnable === 0} onClick={() => void run({ all: true })}>
              <Icon name="play" size={12} />
              Run all
            </button>
            <button className="btn btn-sm" disabled={busy || running || !(c.done ?? 0)} onClick={() => void undo({ all: true })}>
              <Icon name="restart" size={12} />
              Undo all
            </button>
            <button className="btn btn-sm btn-ghost" onClick={() => void archive(!plan.archived)}>
              {plan.archived ? "Unarchive" : "Archive"}
            </button>
            <button
              className="btn btn-sm btn-ghost btn-icon crit-text"
              title="Delete plan"
              disabled={busy || running || (c.done ?? 0) > 0 || (c.attention ?? 0) > 0}
              onClick={() => void remove()}
            >
              <Icon name="trash" size={12} />
            </button>
          </div>
        </div>
        <div className="card-b" style={{ display: "flex", flexDirection: "column", gap: 12 }}>
          <div className="row wrap" style={{ gap: 22 }}>
            <Stat label="Ops" value={plan.ops} unit={plan.bytes > 0 ? fmtBytes(plan.bytes) : undefined} />
            <Stat label="Done" value={c.done ?? 0} unit={plan.bytesDone > 0 ? fmtBytes(plan.bytesDone) : undefined} tone="ok" />
            <Stat label="Pending" value={(c.pending ?? 0) + (c.undone ?? 0)} unit={c.undone ? `${c.undone} undone` : undefined} />
            <Stat label="Refused / failed" value={c.failed ?? 0} tone={c.failed ? "warn" : undefined} />
            <Stat label="Needs attention" value={c.attention ?? 0} tone={c.attention ? "crit" : undefined} />
            <div className="stat right" style={{ alignItems: "flex-end" }}>
              <span className="label">Made</span>
              <span className="small muted">
                {plan.createdBy || "unknown"}
                {plan.createdAt ? ` · ${plan.createdAt.slice(0, 10)}` : ""}
              </span>
              {plan.importedAt ? (
                <span className="small faint" title={fmtDateTime(plan.importedAt)}>
                  imported {fmtRelative(plan.importedAt)}
                </span>
              ) : null}
            </div>
          </div>
          <CountsBar counts={c} total={plan.ops} />
          {plan.notes && <div className="small muted">{plan.notes}</div>}
          {plan.duplicatesDir && (
            <div className="small muted">
              Duplicates are gathered into <span className="mono">{plan.duplicatesDir}</span>, never
              deleted. Empty it yourself once you're sure.
            </div>
          )}
          {blocked && <div className="danger-strip">Runs are blocked: {blocked}</div>}
          {plan.warnings.length > 0 && (
            <details className="small">
              <summary className="warn-text" style={{ cursor: "pointer" }}>
                {plan.warnings.length} warning{plan.warnings.length > 1 ? "s" : ""} from the import
              </summary>
              <ul className="org-list">
                {plan.warnings.map((w, i) => (
                  <li key={i}>{w}</li>
                ))}
              </ul>
            </details>
          )}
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
        <div className="card-h wrap" style={{ gap: 10 }}>
          <div className="choice-row wrap">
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
                className={`choice ${state === key ? "selected" : ""}`}
                onClick={() => {
                  setState(String(key));
                  setOffset(0);
                }}
              >
                {label}
                {n !== undefined && <span className="faint num" style={{ marginLeft: 5 }}>{n ?? 0}</span>}
              </button>
            ))}
          </div>
          <input
            className="input"
            style={{ maxWidth: 260 }}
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
            {page && page.total > 0 && (
              <>
                <span className="num">
                  {offset + 1}–{Math.min(offset + PAGE, page.total)} of {page.total}
                </span>
                <button className="btn btn-sm btn-ghost btn-icon" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - PAGE))} title="Previous page">
                  <Icon name="chevronRight" size={12} className="flip" />
                </button>
                <button className="btn btn-sm btn-ghost btn-icon" disabled={offset + PAGE >= page.total} onClick={() => setOffset(offset + PAGE)} title="Next page">
                  <Icon name="chevronRight" size={12} />
                </button>
              </>
            )}
          </div>
        </div>
        <div className="card-b flush">
          <div className="table-scroll">
            <table className="table org-ops">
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
                  <th style={{ width: 96 }}>State</th>
                  <th>Move</th>
                  <th className="r">Size</th>
                  <th>Detail</th>
                  <th className="r" style={{ width: 120 }}>
                    Actions
                  </th>
                </tr>
              </thead>
              <tbody>
                {(page?.ops ?? []).map((op) => (
                  <OpRow
                    key={op.id}
                    op={op}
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
          <span className="small faint right">
            every step, written to disk before it happens
          </span>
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
      <span className={`v ${tone && value > 0 ? `${tone}-text` : ""}`} style={{ fontSize: 17 }}>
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
        <span className="small faint right">click a batch to list its ops</span>
      </div>
      <div className="card-b flush">
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th style={{ width: 28 }} />
                <th>Batch</th>
                <th className="r">Ops</th>
                <th style={{ width: 180 }}>Progress</th>
                <th className="r">Size</th>
                <th className="r" style={{ width: 170 }}>
                  Actions
                </th>
              </tr>
            </thead>
            <tbody>
              {plan.batches.map((b) => {
                const runnable = (b.counts.pending ?? 0) + (b.counts.failed ?? 0) + (b.counts.undone ?? 0);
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
                    <td style={{ cursor: "pointer" }} onClick={() => onFilter(b.id)}>
                      <div style={{ fontWeight: 550 }}>{b.title}</div>
                      <div className="small faint">
                        <span className="mono">{b.id}</span>
                        {b.kinds.gather ? ` · ${b.kinds.gather} duplicate${b.kinds.gather > 1 ? "s" : ""}` : ""}
                        {b.notes ? ` · ${b.notes}` : ""}
                      </div>
                    </td>
                    <td className="r num">
                      <span className="ok-text">{b.counts.done ?? 0}</span>
                      <span className="faint"> / {b.ops}</span>
                      {b.counts.failed ? <div className="small warn-text">{b.counts.failed} refused</div> : null}
                      {b.counts.attention ? <div className="small crit-text">{b.counts.attention} attention</div> : null}
                    </td>
                    <td>
                      <CountsBar counts={b.counts} total={b.ops} />
                    </td>
                    <td className="r num small muted">{b.bytes > 0 ? fmtBytes(b.bytes) : "—"}</td>
                    <td className="r">
                      <div className="row" style={{ justifyContent: "flex-end", gap: 4 }}>
                        <button className="btn btn-sm btn-ghost" disabled={busy} onClick={() => onCheck(b)} title="Check this batch (changes nothing)">
                          Check
                        </button>
                        <button className="btn btn-sm" disabled={disabled || runnable === 0} onClick={() => onRun(b)}>
                          Run
                        </button>
                        <button className="btn btn-sm btn-ghost" disabled={busy || !(b.counts.done ?? 0)} onClick={() => onUndo(b)}>
                          Undo
                        </button>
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

function OpRow({
  op,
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
  if (op.msg && op.state !== "pending") {
    detail = (
      <span className={op.state === "failed" ? "warn-text" : op.state === "attention" ? "crit-text" : "muted"} title={op.msg}>
        {op.msg}
      </span>
    );
  } else if (op.check) {
    detail = op.check.ok ? (
      <span className="ok-text" title={`checked ${fmtTime(op.check.ts)}`}>
        ready · {op.check.steps} step{op.check.steps === 1 ? "" : "s"} on {op.check.drives} drive
        {op.check.drives === 1 ? "" : "s"}
      </span>
    ) : (
      <span className="warn-text" title={op.check.msg}>
        blocked: {op.check.msg}
      </span>
    );
  }
  return (
    <tr className={selected ? "org-active" : undefined}>
      <td>
        <input type="checkbox" aria-label={`select ${op.id}`} checked={selected} onChange={onSelect} />
      </td>
      <td>
        <StateBadge state={op.state} />
        <div className="small faint" style={{ marginTop: 3 }}>
          {op.kind === "gather" ? "duplicate" : op.kind === "rmdir" ? "empty folder" : op.type === "dir" ? "folder" : "file"}
        </div>
      </td>
      <td>
        {op.kind === "rmdir" ? <RemovePath path={op.from} /> : <PathPair from={op.from} to={op.to} />}
        <div className="small faint" style={{ marginTop: 2 }}>
          <span className="mono">{op.id}</span>
          {op.with?.length ? ` · +${op.with.length} sidecar${op.with.length > 1 ? "s" : ""}` : ""}
          {op.keeper && (
            <>
              {" "}· keeps <span className="mono">{op.keeper}</span> (byte check
              {op.with?.length ? (op.sidecar === "move" ? ", sidecar moved even if it differs" : ", sidecar must match") : ""})
            </>
          )}
          {op.note ? ` · ${op.note}` : ""}
        </div>
      </td>
      <td className="r num small muted">{op.bytes >= 0 ? fmtBytes(op.bytes) : "—"}</td>
      <td className="small org-detail">{detail}</td>
      <td className="r">
        <div className="row" style={{ justifyContent: "flex-end", gap: 4 }}>
          {runnable && (
            <button className="btn btn-sm" disabled={disabled} onClick={onRun}>
              {opVerb(op)}
            </button>
          )}
          {op.canUndo && (
            <button className="btn btn-sm btn-ghost" disabled={busy} onClick={onUndo}>
              Undo
            </button>
          )}
          {op.state === "attention" && (
            <>
              <button className="btn btn-sm btn-primary" disabled={busy} onClick={onRecover}>
                Recover
              </button>
              <button className="btn btn-sm btn-ghost" disabled={busy} onClick={onResolve} title="Mark resolved after checking by hand">
                Resolved…
              </button>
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
      <div className="small faint" style={{ padding: "6px 12px" }}>
        Showing the latest {rows.length} of {data.total} records. The full journal is kept
        with the plan in the panel's data folder.
      </div>
    </div>
  );
}
