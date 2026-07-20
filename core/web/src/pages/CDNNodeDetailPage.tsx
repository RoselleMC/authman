import { useEffect, useMemo, useState } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AdvancedList,
  ApiError,
  BackLink,
  Badge,
  Button,
  Card,
  ConfigGrid,
  ConfigRow,
  ConfirmDialog,
  DetailActions,
  DetailAside,
  DetailBody,
  DetailGrid,
  DetailIdentifier,
  DetailSummary,
  Dialog,
  EmptyState,
  ErrorState,
  Field,
  IPLocation,
  Input,
  PageShell,
  SecretReveal,
  Select,
  SettingsStack,
  Tabs,
  formatAbsTime,
  formatRelativeTime,
  useBackTarget,
  useI18n,
  useListState,
  useToast,
  type ListColumn,
} from "@authman/shared";
import {
  deleteCDNNode,
  fetchCDNNode,
  fetchCDNNodeDeliveries,
  probeCDNNode,
  rotateCDNNodeToken,
  updateCDNNode,
  type CDNDelivery,
  type CDNNode,
  type PortalRuntimeConfig,
} from "../api/admin";

type DetailTab = "overview" | "deliveries";

interface CDNNodeForm {
  name: string;
  runtime: PortalRuntimeConfig;
}

export function CDNNodeDetailPage() {
  const { id = "" } = useParams<{ id: string }>();
  const { t, tError } = useI18n();
  const navigate = useNavigate();
  const backTarget = useBackTarget("/cdn");
  const [searchParams, setSearchParams] = useSearchParams();
  const [tab, setTab] = useState<DetailTab>(() => searchParams.get("tab") === "deliveries" ? "deliveries" : "overview");
  const [form, setForm] = useState<CDNNodeForm | null>(null);
  const [token, setToken] = useState<{ token_once: string; token_fingerprint: string } | null>(null);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const toast = useToast();
  const qc = useQueryClient();
  const deliveryList = useListState({ urlPrefix: "cdnDeliveries", urlSync: false, defaults: { pageSize: 25, hidden: ["id", "error"] } });

  const nodeQ = useQuery({ queryKey: ["admin.cdn.node", id], queryFn: () => fetchCDNNode(id), enabled: Boolean(id), refetchInterval: 10_000, refetchIntervalInBackground: false });
  const deliveriesQ = useQuery({ queryKey: ["admin.cdn.node.deliveries", id], queryFn: () => fetchCDNNodeDeliveries(id), enabled: Boolean(id) && tab === "deliveries", refetchInterval: 5_000, refetchIntervalInBackground: false });
  useEffect(() => {
    if (nodeQ.data) setForm(toForm(nodeQ.data));
  }, [nodeQ.data]);

  const saveMut = useMutation({
    mutationFn: () => updateCDNNode(id, { name: form!.name.trim(), runtime_config: form!.runtime }),
    onSuccess: (node) => {
      setForm(toForm(node));
      toast.push({ tone: "success", title: t("admin.cdn.node.saved") });
      void qc.invalidateQueries({ queryKey: ["admin.cdn.node", id] });
      void qc.invalidateQueries({ queryKey: ["admin.cdn.nodes"] });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("common.unknown")),
  });
  const probeMut = useMutation({
    mutationFn: () => probeCDNNode(id),
    onSuccess: () => {
      toast.push({ tone: "success", title: t("admin.cdn.node.probe.ok") });
      void qc.invalidateQueries({ queryKey: ["admin.cdn.node", id] });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("admin.cdn.node.probe.failed")),
  });
  const rotateMut = useMutation({
    mutationFn: () => rotateCDNNodeToken(id),
    onSuccess: (result) => {
      setToken(result);
      void qc.invalidateQueries({ queryKey: ["admin.cdn.node", id] });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("common.unknown")),
  });
  const deleteMut = useMutation({
    mutationFn: () => deleteCDNNode(id),
    onSuccess: () => {
      toast.push({ tone: "success", title: t("admin.cdn.node.deleted") });
      navigate("/cdn", { replace: true });
    },
    onError: (error) => toast.danger(error instanceof ApiError ? tError(error.code) : t("common.unknown")),
  });

  if (nodeQ.error || (!nodeQ.isLoading && !nodeQ.data)) {
    return <PageShell><ErrorState error={nodeQ.error} onRetry={() => nodeQ.refetch()} /></PageShell>;
  }
  if (!nodeQ.data || !form) return <PageShell><Card>{t("common.loading")}</Card></PageShell>;

  const node = nodeQ.data;
  const status = node.cdn_status;
  const dirty = JSON.stringify(form) !== JSON.stringify(toForm(node));
  const runtime = form.runtime;
  const patchRuntime = <K extends keyof PortalRuntimeConfig>(key: K, value: PortalRuntimeConfig[K]) => setForm((current) => current ? { ...current, runtime: { ...current.runtime, [key]: value } } : current);
  const deliveryColumns: ListColumn<CDNDelivery>[] = [
    { key: "player", header: t("admin.cdn.delivery.player"), mandatory: true, sortable: true, filter: { type: "text" }, render: (delivery) => <div><strong>{delivery.profile_name || delivery.profile_id}</strong><div className="muted-cell mono">{delivery.profile_id}</div></div> },
    { key: "location", header: t("admin.cdn.delivery.location"), minWidth: "260px", render: (delivery) => <IPLocation ip={delivery.player_ip} geo={delivery.player_geo} /> },
    { key: "status", header: t("admin.cdn.delivery.status"), minWidth: "140px", sortable: true, render: (delivery) => <Badge tone={deliveryTone(delivery)} dot>{delivery.client_status || delivery.status}</Badge> },
    { key: "bytes", header: t("admin.cdn.delivery.bytes"), minWidth: "110px", sortable: true, sortValue: (delivery) => delivery.bytes_delivered, render: (delivery) => formatBytes(delivery.bytes_delivered) },
    { key: "created", header: t("admin.cdn.delivery.created"), minWidth: "130px", sortable: true, sortValue: (delivery) => delivery.created_at, render: (delivery) => formatRelativeTime(delivery.created_at) },
    { key: "error", header: t("admin.cdn.delivery.error"), minWidth: "260px", defaultVisible: false, render: (delivery) => <span className="muted-cell">{delivery.last_error || "—"}</span> },
    { key: "id", header: "ID", minWidth: "300px", defaultVisible: false, render: (delivery) => <code className="mono">{delivery.id}</code> },
  ];

  return (
    <PageShell testId="cdn-node-detail-page">
      <div className="detail-toolbar">
        <BackLink onClick={() => navigate(backTarget)}>{t("admin.cdn.heading")}</BackLink>
        <Tabs<DetailTab>
          value={tab}
          onChange={(next) => { setTab(next); setSearchParams(next === "overview" ? {} : { tab: next }, { replace: true }); }}
          tabs={[
            { value: "overview", label: t("common.overview"), icon: "gauge" },
            { value: "deliveries", label: t("admin.cdn.delivery.heading"), icon: "download" },
          ]}
        />
      </div>
      <DetailGrid>
        <DetailAside>
          <DetailSummary title={node.name} icon="globe" titleMeta={<Badge tone={status.ready ? "success" : status.heartbeat_fresh ? "warning" : "neutral"} dot>{t(status.ready ? "admin.cdn.ready" : "admin.cdn.notReady")}</Badge>}>
            <DetailIdentifier label={t("admin.cdn.node.internalId")} value={node.id} />
            <DetailIdentifier label={t("admin.cdn.node.observedIp")} value={status.observed_ip}>
              <IPLocation ip={status.observed_ip} geo={status.geo} compact />
            </DetailIdentifier>
          </DetailSummary>
          <DetailActions title={t("common.actions")}>
            <Button variant="primary" icon="check" block loading={saveMut.isPending} disabled={!dirty || !form.name.trim()} onClick={() => saveMut.mutate()}>{t("common.save")}</Button>
            <Button variant="secondary" icon="activity" block loading={probeMut.isPending} onClick={() => probeMut.mutate()}>{t("admin.cdn.node.probe")}</Button>
            <Button variant="secondary" icon="refresh" block loading={rotateMut.isPending} onClick={() => rotateMut.mutate()}>{t("admin.nodes.rotateToken")}</Button>
            <Button variant="danger-soft" icon="trash" block onClick={() => setDeleteOpen(true)}>{t("common.delete")}</Button>
          </DetailActions>
        </DetailAside>
        <DetailBody>
          {tab === "deliveries" ? (
            <Card noBody className="table-card">
              <AdvancedList
                title={t("admin.cdn.delivery.heading")}
                description={t("admin.cdn.delivery.desc")}
                loading={deliveriesQ.isLoading}
                rows={deliveriesQ.data ?? []}
                mode="client"
                columns={deliveryColumns}
                rowKey={(delivery) => delivery.id}
                state={deliveryList.state}
                onStateChange={deliveryList.setState}
                empty={<EmptyState icon="download" title={t("admin.cdn.delivery.empty")} />}
                testId="cdn-deliveries-list"
              />
            </Card>
          ) : (
            <SettingsStack>
              <Card title={t("admin.cdn.node.health")} actions={<Badge tone={status.reachable ? "success" : "danger"} dot>{t(status.reachable ? "admin.cdn.node.reachable" : "admin.cdn.node.unreachable")}</Badge>}>
                <ConfigGrid>
                  <ConfigRow k={t("admin.cdn.node.location")} v={<IPLocation ip={status.observed_ip} geo={status.geo} />} />
                  <ConfigRow k={t("admin.cdn.node.manifest")} v={status.manifest_current ? t("admin.cdn.node.synced") : t("admin.cdn.node.pending")} ok={status.manifest_current} />
                  <ConfigRow k={t("admin.cdn.node.cache")} v={`${status.cached_assets} · ${formatBytes(status.cached_bytes)}`} />
                  <ConfigRow k={t("admin.cdn.node.active")} v={String(status.active_transfers)} />
                  <ConfigRow k={t("admin.cdn.node.egress")} v={`${formatBytes(status.egress_bytes_per_second)}/s`} />
                  <ConfigRow k={t("admin.cdn.node.successRate")} v={status.completed_transfers + status.failed_transfers ? `${(status.success_rate * 100).toFixed(1)}%` : "—"} />
                  <ConfigRow k={t("admin.cdn.node.probeLatency")} v={status.last_probe_at ? `${status.probe_latency_millis} ms · ${formatRelativeTime(status.last_probe_at)}` : "—"} />
                  <ConfigRow k={t("admin.cdn.node.lastSync")} v={status.last_sync_at ? formatAbsTime(status.last_sync_at) : "—"} />
                </ConfigGrid>
                {status.last_sync_error || status.probe_error ? <p className="protocol-pack-error">{status.last_sync_error || status.probe_error}</p> : null}
              </Card>

              <Card title={t("admin.cdn.node.serving")}>
                <div className="route-selection-list">
                  <label className="toggle-row">
                    <input type="checkbox" checked={runtime.serving_enabled !== false} onChange={(event) => patchRuntime("serving_enabled", event.currentTarget.checked)} />
                    <span><strong>{t("admin.cdn.node.serving.enabled")}</strong><small>{t("admin.cdn.node.serving.enabled.hint")}</small></span>
                  </label>
                </div>
                <div className="settings-form-grid" style={{ marginTop: 16 }}>
                  <Field label={t("admin.nodes.field.name")}><Input value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} /></Field>
                  <Field label={t("admin.cdn.node.publicUrl")} hint={t("admin.cdn.node.publicUrl.hint")}><Input value={runtime.public_base_url || ""} onChange={(event) => patchRuntime("public_base_url", event.target.value)} placeholder="https://cdn.example.com" mono /></Field>
                  <Field label={t("admin.cdn.node.syncInterval")}><Input type="number" min={5} max={3600} value={runtime.sync_interval_seconds ?? 30} onChange={(event) => patchRuntime("sync_interval_seconds", numberValue(event.target.value, 30))} affix="s" /></Field>
                  <Field label={t("admin.cdn.node.syncTimeout")} hint={t("admin.cdn.node.syncTimeout.hint")}><Input type="number" min={60} max={86400} value={runtime.sync_download_timeout_seconds ?? 3600} onChange={(event) => patchRuntime("sync_download_timeout_seconds", numberValue(event.target.value, 3600))} affix="s" /></Field>
                  <Field label={t("admin.cdn.node.probeInterval")}><Input type="number" min={10} max={600} value={runtime.health_probe_interval_seconds ?? 30} onChange={(event) => patchRuntime("health_probe_interval_seconds", numberValue(event.target.value, 30))} affix="s" /></Field>
                  <Field label={t("admin.cdn.node.probePath")}><Input value={runtime.health_probe_path || "/healthz"} onChange={(event) => patchRuntime("health_probe_path", event.target.value)} mono /></Field>
                  <Field label={t("admin.cdn.node.ticketTtl")}><Input type="number" min={60} max={3600} value={runtime.ticket_ttl_seconds ?? 900} onChange={(event) => patchRuntime("ticket_ttl_seconds", numberValue(event.target.value, 900))} affix="s" /></Field>
                </div>
              </Card>

              <Card title={t("admin.cdn.node.geography")}>
                <div className="settings-form-grid">
                  <Field label={t("admin.cdn.node.locationMode")}>
                    <Select value={runtime.location_mode || "auto"} onChange={(value) => patchRuntime("location_mode", value)} options={[{ value: "auto", label: t("admin.cdn.node.location.auto") }, { value: "manual", label: t("admin.cdn.node.location.manual") }]} />
                  </Field>
                  <Field label={t("admin.cdn.node.scope")}>
                    <Select value={runtime.scope_level || "global"} onChange={(value) => patchRuntime("scope_level", value)} options={[{ value: "global", label: t("admin.cdn.node.scope.global") }, { value: "country", label: t("admin.cdn.node.scope.country") }, { value: "region", label: t("admin.cdn.node.scope.region") }, { value: "city", label: t("admin.cdn.node.scope.city") }]} />
                  </Field>
                  {runtime.location_mode === "manual" ? (
                    <>
                      <Field label={t("admin.cdn.node.countryCode")}><Input value={runtime.location_country_code || ""} onChange={(event) => patchRuntime("location_country_code", event.target.value.toUpperCase())} maxLength={2} mono /></Field>
                      <Field label={t("admin.cdn.node.country")}><Input value={runtime.location_country || ""} onChange={(event) => patchRuntime("location_country", event.target.value)} /></Field>
                      <Field label={t("admin.cdn.node.region")}><Input value={runtime.location_region || ""} onChange={(event) => patchRuntime("location_region", event.target.value)} /></Field>
                      <Field label={t("admin.cdn.node.city")}><Input value={runtime.location_city || ""} onChange={(event) => patchRuntime("location_city", event.target.value)} /></Field>
                      <Field label={t("admin.cdn.node.latitude")}><Input type="number" min={-90} max={90} step="any" value={runtime.location_latitude ?? ""} onChange={(event) => patchRuntime("location_latitude", nullableNumber(event.target.value))} /></Field>
                      <Field label={t("admin.cdn.node.longitude")}><Input type="number" min={-180} max={180} step="any" value={runtime.location_longitude ?? ""} onChange={(event) => patchRuntime("location_longitude", nullableNumber(event.target.value))} /></Field>
                    </>
                  ) : null}
                  {runtime.scope_level !== "global" ? <Field label={t("admin.cdn.node.scopeCountry")} hint={t("admin.cdn.node.scopeCountry.hint")}><Input value={runtime.scope_country_code || ""} onChange={(event) => patchRuntime("scope_country_code", event.target.value.toUpperCase())} maxLength={2} mono /></Field> : null}
                  {runtime.scope_level === "region" || runtime.scope_level === "city" ? <Field label={t("admin.cdn.node.scopeRegion")}><Input value={runtime.scope_region || ""} onChange={(event) => patchRuntime("scope_region", event.target.value)} /></Field> : null}
                  {runtime.scope_level === "city" ? <Field label={t("admin.cdn.node.scopeCity")}><Input value={runtime.scope_city || ""} onChange={(event) => patchRuntime("scope_city", event.target.value)} /></Field> : null}
                </div>
              </Card>

              <Card title={t("admin.cdn.node.limits")}>
                <div className="settings-form-grid">
                  <Field label={t("admin.cdn.node.maxConcurrent")} hint={t("admin.cdn.node.zeroUnlimited")}><Input type="number" min={0} value={runtime.max_concurrent_transfers ?? 0} onChange={(event) => patchRuntime("max_concurrent_transfers", numberValue(event.target.value, 0))} /></Field>
                  <Field label={t("admin.cdn.node.maxBandwidth")} hint={t("admin.cdn.node.zeroUnlimited")}><Input type="number" min={0} step="0.1" value={runtime.max_bandwidth_mbps ?? 0} onChange={(event) => patchRuntime("max_bandwidth_mbps", numberValue(event.target.value, 0))} trail="Mbps" className="input--unit-wide" /></Field>
                  <Field label={t("admin.cdn.node.transferBandwidth")} hint={t("admin.cdn.node.zeroUnlimited")}><Input type="number" min={0} step="0.1" value={runtime.per_transfer_bandwidth_mbps ?? 0} onChange={(event) => patchRuntime("per_transfer_bandwidth_mbps", numberValue(event.target.value, 0))} trail="Mbps" className="input--unit-wide" /></Field>
                  <Field label={t("admin.cdn.node.selectionWeight")} hint={t("admin.cdn.node.selectionWeight.hint")}><Input type="number" min={1} max={1000} value={runtime.selection_weight ?? 100} onChange={(event) => patchRuntime("selection_weight", numberValue(event.target.value, 100))} /></Field>
                </div>
              </Card>
            </SettingsStack>
          )}
        </DetailBody>
      </DetailGrid>

      <Dialog open={Boolean(token)} onClose={() => setToken(null)} icon="key" iconTone="warning" title={t("admin.nodes.secret.heading")} desc={t("admin.cdn.node.token.desc")} footer={<Button variant="primary" onClick={() => setToken(null)}>{t("admin.nodes.copiedDone")}</Button>}>
        {token ? <SecretReveal value={token.token_once} /> : null}
      </Dialog>
      <ConfirmDialog open={deleteOpen} onCancel={() => setDeleteOpen(false)} onConfirm={() => deleteMut.mutate()} title={t("admin.cdn.node.delete")} body={t("admin.cdn.node.delete.desc")} confirmLabel={t("common.delete")} destructive loading={deleteMut.isPending} />
    </PageShell>
  );
}

function toForm(node: CDNNode): CDNNodeForm {
  return { name: node.name, runtime: { ...(node.runtime_config ?? {}) } };
}

function numberValue(value: string, fallback: number): number {
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : fallback;
}

function nullableNumber(value: string): number | null {
  if (!value.trim()) return null;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  const index = Math.min(Math.floor(Math.log(value) / Math.log(1024)), units.length - 1);
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

function deliveryTone(delivery: CDNDelivery): "success" | "warning" | "danger" | "neutral" {
  if (delivery.client_status === "successfully_loaded" || delivery.status === "completed") return "success";
  if (delivery.status === "failed" || delivery.status === "expired" || delivery.client_status.startsWith("failed") || delivery.client_status === "declined") return "danger";
  if (delivery.status === "started" || delivery.status === "reserved") return "warning";
  return "neutral";
}
