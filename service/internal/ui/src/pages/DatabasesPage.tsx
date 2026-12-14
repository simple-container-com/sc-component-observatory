import { useQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { ApiError, api, describeError } from "@/api/client";
import type { Database, DatabaseMember } from "@/api/types";
import { Empty, ErrorBox, Pill, Spinner, exact, relTime } from "@/components/bits";

function formatLag(bytes: number): string {
  // -1 is Patroni's "unknown", which is not the same as no lag.
  if (bytes < 0) return "unknown";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

function isLeader(m: DatabaseMember): boolean {
  return m.role === "leader" || m.role === "standby_leader";
}

function DatabaseCard({ db }: { db: Database }) {
  const tone = !db.reachable ? "warn" : db.healthy ? "accent" : "warn";
  const label = !db.reachable ? "unreachable" : db.healthy ? "healthy" : "degraded";
  return (
    <div className="card overflow-hidden">
      <div className="flex flex-wrap items-center gap-2 border-b border-line px-4 py-3">
        <span className="font-medium">{db.cluster}</span>
        <Pill>{db.namespace}</Pill>
        <Pill tone={tone}>{label}</Pill>
        {db.timeline ? <span className="ml-auto text-xs text-muted tnum">timeline {db.timeline}</span> : null}
      </div>
      {db.problems.length > 0 && (
        <ul className="space-y-1 border-b border-line bg-warn/5 px-4 py-2 text-xs text-warn">
          {db.problems.map((p) => (
            <li key={p}>{p}</li>
          ))}
        </ul>
      )}
      {db.members.length === 0 ? (
        <p className="px-4 py-3 text-sm text-muted">No members reported.</p>
      ) : (
        <table className="w-full text-left text-sm">
          <thead className="text-xs text-muted">
            <tr>
              <th className="px-4 py-2 font-normal">Member</th>
              <th className="px-4 py-2 font-normal">Role</th>
              <th className="px-4 py-2 font-normal">State</th>
              <th className="px-4 py-2 text-right font-normal">Lag</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line">
            {db.members.map((m) => (
              <tr key={m.name}>
                <td className="px-4 py-2 font-mono text-xs">{m.name}</td>
                <td className="px-4 py-2">{isLeader(m) ? <Pill tone="accent">{m.role}</Pill> : m.role}</td>
                <td className="px-4 py-2">{m.state}</td>
                <td className="px-4 py-2 text-right tnum">{isLeader(m) ? "—" : formatLag(m.lag_bytes)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

export function DatabasesPage() {
  const q = useQuery({
    queryKey: ["databases"],
    queryFn: api.databases,
    // The watcher sweeps every 30s by default; polling faster only
    // re-reads the same snapshot.
    refetchInterval: 15_000,
    retry: false,
  });

  if (q.isLoading) return <Spinner label="Loading databases…" />;
  if (q.error) {
    // The route is only mounted when the Postgres watcher is enabled.
    if (q.error instanceof ApiError && q.error.status === 404) {
      return (
        <Empty title="Postgres watcher is not enabled">
          Set <code className="font-mono text-xs">OBSERVATORY_PG_WATCH_INTERVAL</code> to watch Patroni clusters.
        </Empty>
      );
    }
    return <ErrorBox message={describeError(q.error)} onRetry={() => void q.refetch()} />;
  }

  const dbs = q.data?.databases ?? [];
  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <p className="text-sm text-muted" title={q.data?.sweptAt ? exact(q.data.sweptAt) : undefined}>
          {q.data?.sweptAt ? `Last sweep ${relTime(q.data.sweptAt)}` : "No sweep has finished yet"}
        </p>
        <button className="btn inline-flex items-center gap-1.5" onClick={() => void q.refetch()} disabled={q.isFetching}>
          <RefreshCw className={q.isFetching ? "h-3.5 w-3.5 animate-spin" : "h-3.5 w-3.5"} />
          Refresh
        </button>
      </div>
      {q.data?.error && <ErrorBox message={q.data.error} />}
      {dbs.length === 0 && !q.data?.error ? (
        <Empty title="No Postgres clusters found">The watcher has not seen any Spilo pods yet.</Empty>
      ) : (
        dbs.map((db) => <DatabaseCard key={`${db.namespace}/${db.cluster}`} db={db} />)
      )}
    </div>
  );
}
