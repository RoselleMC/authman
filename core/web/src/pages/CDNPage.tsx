import { useMemo, useState } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AdvancedList,
  ApiError,
  Badge,
  Button,
  Card,
  ConfirmDialog,
  Dialog,
  EmptyState,
  ErrorState,
  Field,
  Icon,
  IconButton,
  IPLocation,
  Input,
  PageHeader,
  PageShell,
  SecretReveal,
  formatRelativeTime,
  navigateWithBack,
  useI18n,
  useListState,
  useToast,
  type ListColumn,
} from "@authman/shared";
import { createNode, deleteCDNNode, fetchCDNNodes, type CDNNode, type ListFilters } from "../api/admin";
import { useSession } from "../auth/SessionContext";

interface IssuedToken {
  name: string;
  token_once: string;
  token_fingerprint: string;
}

export function CDNPage() {
  const { t, tError } = useI18n();
  const { user } = useSession();
  const navigate = useNavigate();
  const location = useLocation();
  const toast = useToast();
  const qc = useQueryClient();
  const nodeList = useListState({ urlPrefix: "cdnNodes", defaults: { pageSize: 25 }, storageScope: user?.id });
  const [issueOpen, setIssueOpen] = useState(false);
  const [issueName, setIssueName] = useState("");
  const [issuedToken, setIssuedToken] = useState<IssuedToken | null>(null);
  const [deleteNodeTarget, setDeleteNodeTarget] = useState<CDNNode | null>(null);

  const nodeFilters = useMemo<ListFilters>(() => {
    const next: ListFilters = { page: nodeList.state.page, page_size: nodeList.state.pageSize };
    const query = (nodeList.state.filters.name ?? "").trim();
    if (query) next.q = query;
    const status = nodeList.state.filters.status;
    if (status) next.status = status;
    if (nodeList.state.sortKey) {
      next.sort = nodeList.state.sortKey;
      next.dir = nodeList.state.sortDir;
    }
    return next;
  }, [nodeList.state]);

  const nodesQ = useQuery({
    queryKey: ["admin.cdn.nodes", nodeFilters],
    queryFn: () => fetchCDNNodes(nodeFilters),
    refetchInterval: 10_000,
    refetchIntervalInBackground: false,
  });

  const issueMut = useMutation({
    mutationFn: (name: string) => createNode({ name, kind: "cdn" }),
    onSuccess: (result, name) => {
      setIssueOpen(false);
      setIssueName("");
      setIssuedToken({ name, token_once: result.token_once, token_fingerprint: result.token_fingerprint });
      void qc.invalidateQueries({ queryKey: ["admin.cdn.nodes"] });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("common.unknown")),
  });
  const deleteNodeMut = useMutation({
    mutationFn: (id: string) => deleteCDNNode(id),
    onSuccess: () => {
      setDeleteNodeTarget(null);
      toast.push({ tone: "success", title: t("admin.cdn.node.deleted") });
      void qc.invalidateQueries({ queryKey: ["admin.cdn.nodes"] });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("common.unknown")),
  });

  const nodeColumns: ListColumn<CDNNode>[] = [
    {
      key: "name",
      header: t("admin.cdn.col.name"),
      mandatory: true,
      sortable: true,
      filter: { type: "text" },
      render: (entry) => <div className="node-name"><span className="node-ico"><Icon name="globe" size={15} /></span>{entry.name}</div>,
    },
    {
      key: "ready",
      header: t("admin.cdn.col.ready"),
      minWidth: "110px",
      render: (entry) => <Badge tone={entry.cdn_status?.ready ? "success" : entry.cdn_status?.heartbeat_fresh ? "warning" : "neutral"} dot>{t(entry.cdn_status?.ready ? "admin.cdn.ready" : "admin.cdn.notReady")}</Badge>,
    },
    {
      key: "location",
      header: t("admin.cdn.col.location"),
      minWidth: "280px",
      render: (entry) => <IPLocation ip={entry.cdn_status?.observed_ip} geo={entry.cdn_status?.geo} />,
    },
    {
      key: "load",
      header: t("admin.cdn.col.load"),
      minWidth: "150px",
      render: (entry) => <span>{entry.cdn_status?.active_transfers ?? 0} · {formatRate(entry.cdn_status?.egress_bytes_per_second ?? 0)}</span>,
    },
    {
      key: "cache",
      header: t("admin.cdn.col.cache"),
      minWidth: "150px",
      render: (entry) => <span>{entry.cdn_status?.cached_assets ?? 0} · {formatBytes(entry.cdn_status?.cached_bytes ?? 0)}</span>,
    },
    {
      key: "success",
      header: t("admin.cdn.col.success"),
      minWidth: "110px",
      render: (entry) => <span>{formatPercent(entry.cdn_status?.success_rate ?? 0)}</span>,
    },
    {
      key: "status",
      header: t("admin.nodes.col.status"),
      sortable: true,
      filter: { type: "select", options: [{ value: "", label: t("common.all") }, { value: "active", label: t("admin.nodes.status.active") }, { value: "stale", label: t("admin.nodes.status.stale") }] },
      render: (entry) => <Badge tone={entry.status === "active" ? "success" : entry.status === "stale" ? "warning" : "neutral"} dot>{t(`admin.nodes.status.${entry.status}`, entry.status)}</Badge>,
    },
    {
      key: "heartbeat",
      header: t("admin.nodes.col.heartbeat"),
      minWidth: "130px",
      sortable: true,
      render: (entry) => <span className="muted-cell">{formatRelativeTime(entry.last_seen_at)}</span>,
    },
    {
      key: "actions",
      header: "",
      mandatory: true,
      width: "44px",
      minWidth: "44px",
      align: "right",
      sticky: "right",
      render: (entry) => <IconButton name="trash" size={16} label={t("common.delete")} onClick={(event) => { event.stopPropagation(); setDeleteNodeTarget(entry); }} />,
    },
  ];

  return (
    <PageShell testId="cdn-page">
      <PageHeader title={t("admin.cdn.heading")} desc={t("admin.cdn.desc")} />
      {nodesQ.error ? <ErrorState error={nodesQ.error} onRetry={() => nodesQ.refetch()} /> : null}
      <Card noBody className="table-card">
        <AdvancedList
          title={t("admin.cdn.tab.nodes")}
          loading={nodesQ.isLoading}
          rows={nodesQ.data?.rows ?? []}
          mode="server"
          total={nodesQ.data?.meta.total ?? 0}
          columns={nodeColumns}
          rowKey={(entry) => entry.id}
          state={nodeList.state}
          onStateChange={nodeList.setState}
          primaryActions={<Button size="sm" variant="primary" icon="plus" onClick={() => setIssueOpen(true)}>{t("admin.cdn.node.issue")}</Button>}
          onRowClick={(entry) => navigateWithBack(navigate, `/cdn/${encodeURIComponent(entry.id)}`, location)}
          empty={<EmptyState icon="globe" title={t("admin.cdn.node.empty")} description={t("admin.cdn.node.empty.desc")} />}
          testId="cdn-nodes-list"
        />
      </Card>

      <Dialog open={issueOpen} onClose={() => !issueMut.isPending && setIssueOpen(false)} icon="plus" iconTone="primary" title={t("admin.cdn.node.issue")} desc={t("admin.cdn.node.issue.desc")} footer={<><Button variant="ghost" onClick={() => setIssueOpen(false)}>{t("common.cancel")}</Button><Button variant="primary" loading={issueMut.isPending} disabled={!issueName.trim()} onClick={() => issueMut.mutate(issueName.trim())}>{t("admin.nodes.issueToken.submit")}</Button></>}>
        <Field label={t("admin.nodes.field.name")}><Input value={issueName} onChange={(event) => setIssueName(event.target.value)} placeholder="edge-sydney-1" mono /></Field>
      </Dialog>
      <Dialog open={Boolean(issuedToken)} onClose={() => setIssuedToken(null)} icon="key" iconTone="warning" title={t("admin.nodes.secret.heading")} desc={t("admin.cdn.node.token.desc")} footer={<Button variant="primary" onClick={() => setIssuedToken(null)}>{t("admin.nodes.copiedDone")}</Button>}>
        {issuedToken ? <><SecretReveal value={issuedToken.token_once} /><p className="dialog-note" style={{ marginTop: 12 }}>{issuedToken.name} · <code className="mono">{issuedToken.token_fingerprint}</code></p></> : null}
      </Dialog>
      <ConfirmDialog open={Boolean(deleteNodeTarget)} onCancel={() => setDeleteNodeTarget(null)} onConfirm={() => deleteNodeTarget && deleteNodeMut.mutate(deleteNodeTarget.id)} title={t("admin.cdn.node.delete")} body={t("admin.cdn.node.delete.desc")} confirmLabel={t("common.delete")} destructive loading={deleteNodeMut.isPending} />
    </PageShell>
  );
}

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  const index = Math.min(Math.floor(Math.log(value) / Math.log(1024)), units.length - 1);
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

function formatRate(value: number): string {
  return `${formatBytes(value)}/s`;
}

function formatPercent(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "—";
  return `${(value * 100).toFixed(1)}%`;
}
