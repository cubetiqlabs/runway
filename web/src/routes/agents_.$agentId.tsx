import { useEffect, useMemo, useState } from "react"
import { createFileRoute, Link, useNavigate } from "@tanstack/react-router"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  ArrowLeft01Icon,
  RefreshIcon,
  PauseCircleIcon,
  PlayIcon,
  Delete02Icon,
  Key01Icon,
  Copy01Icon,
  CleaningBucketIcon,
} from "@hugeicons/core-free-icons"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { AreaLineMetricChart, type TimeSeriesPoint } from "@/components/ui/chart"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Field, FieldLabel } from "@/components/ui/field"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { DataTable, type DataTableColumn, type SortDirection } from "@/components/data-table"
import { StatusBadge } from "@/components/status-badge"
import { api } from "@/lib/api"
import {
  agentDetailQueryOptions,
  agentTasksQueryOptions,
  eventsQueryOptions,
  queryKeys,
} from "@/lib/query"
import { useAppSelector } from "@/lib/store"
import type { AgentMetricPoint, AgentTask, EventRecord, RegisterAgentResponse } from "@/lib/types"
import { toast } from "sonner"

export const Route = createFileRoute("/agents_/$agentId")({
  component: AgentDetailPage,
})

const TELEMETRY_WINDOW_ITEMS: Record<string, string> = {
  "15m": "Last 15m",
  "1h": "Last 1h",
  "6h": "Last 6h",
  "24h": "Last 24h",
}

function formatDuration(sec?: number): string {
  if (!sec || sec <= 0) return "—"
  const d = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  return `${m}m`
}

function formatMS(ms?: number): string {
  if (!ms || ms <= 0) return "—"
  if (ms < 1000) return `${ms} ms`
  const s = Math.round(ms / 100) / 10
  if (s < 60) return `${s}s`
  return `${Math.floor(s / 60)}m ${Math.round(s % 60)}s`
}

type AgentMetricKey =
  | "cpu_usage_percent"
  | "memory_usage_percent"
  | "disk_usage_percent"
  | "load_avg_1"
  | "cache_size_mb"
  | "cache_hit_rate"

const PRUNE_SCOPE_OPTIONS = [
  {
    value: "all",
    label: "All Caches",
    description:
      "Remove dormant build/repo caches, unleased DinD layers, unused images & BuildKit cache",
  },
  {
    value: "build_cache",
    label: "Build Caches Only",
    description: "Remove dormant runway-cache-* volumes & local build cache directories",
  },
  {
    value: "repo_cache",
    label: "Repository Checkout Caches",
    description: "Remove unleased runway-repo-* persistent git workspace volumes",
  },
  {
    value: "dind_cache",
    label: "DinD Layer Caches",
    description: "Remove unleased runway-dind-cache-* Docker-in-Docker storage volumes",
  },
  {
    value: "docker_unused",
    label: "Unused Docker Images & BuildKit",
    description: "Prune unused cached images and Docker BuildKit cache without wiping runner caches",
  },
] as const

function MetricCard({
  title,
  unit,
  color,
  points,
  metricKey,
}: {
  title: string
  unit: string
  color: string
  points: AgentMetricPoint[]
  metricKey: AgentMetricKey
}) {
  const readMetric = (pt: AgentMetricPoint): number => Number(pt[metricKey] ?? 0)
  const latest = points.length > 0 ? readMetric(points[points.length - 1]) : 0
  const peak = points.reduce((acc, p) => Math.max(acc, readMetric(p)), 0)

  const series = useMemo<TimeSeriesPoint[]>(
    () =>
      points.map((pt) => ({
        label: pt.timestamp
          ? new Date(pt.timestamp).toLocaleTimeString([], {
              hour: "2-digit",
              minute: "2-digit",
              second: "2-digit",
            })
          : "—",
        value: Number(Number(pt[metricKey] ?? 0).toFixed(2)),
      })),
    [points, metricKey]
  )

  return (
    <Card>
      <CardHeader className="pb-2">
        <div className="flex items-center justify-between gap-2">
          <CardDescription>{title}</CardDescription>
          <span className="font-mono text-sm font-semibold">
            {latest.toFixed(1)}
            {unit}
          </span>
        </div>
      </CardHeader>
      <CardContent className="space-y-1.5">
        <AreaLineMetricChart
          data={series}
          ariaLabel={`${title} telemetry history chart`}
          color={color}
          height={115}
        />
        <div className="flex items-center justify-between text-[10px] text-muted-foreground">
          <span>{points.length} samples</span>
          <span>
            Peak: {peak.toFixed(1)}
            {unit}
          </span>
        </div>
      </CardContent>
    </Card>
  )
}

function AgentDetailPage() {
  const { agentId } = Route.useParams()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const livePolling = useAppSelector((s) => s.livePolling)

  const [windowRange, setWindowRange] = useState("1h")

  // Tasks table state
  const [taskPage, setTaskPage] = useState(1)
  const [taskPageSize, setTaskPageSize] = useState(10)
  const [taskSearch, setTaskSearch] = useState("")
  const [taskStatus, setTaskStatus] = useState("all")
  const [taskSortBy, setTaskSortBy] = useState("created_at")
  const [taskSortDir, setTaskSortDir] = useState<SortDirection>("desc")

  // Events table state
  const [eventPage, setEventPage] = useState(1)
  const [eventPageSize, setEventPageSize] = useState(10)
  const [eventSearch, setEventSearch] = useState("")

  const [issued, setIssued] = useState<RegisterAgentResponse | null>(null)
  const [deleteOpen, setDeleteOpen] = useState(false)
  const [pruneOpen, setPruneOpen] = useState(false)
  const [pruneScope, setPruneScope] = useState<string>("all")

  const detailQuery = useQuery({
    ...agentDetailQueryOptions(agentId, windowRange),
    placeholderData: keepPreviousData,
    refetchInterval: (query) => {
      if (!livePolling) return false
      return query.state.data?.agent.status === "draining" ? 4_000 : 5_000
    },
  })

  const tasksQuery = useQuery({
    ...agentTasksQueryOptions(agentId, {
      limit: taskPageSize,
      page: taskPage,
      status: taskStatus,
      search: taskSearch.trim() || undefined,
      sort_by: taskSortBy,
      sort_dir: taskSortDir,
    }),
    placeholderData: keepPreviousData,
    refetchInterval: livePolling ? 10_000 : false,
  })

  const eventsQuery = useQuery({
    ...eventsQueryOptions({
      resource_id: agentId,
      limit: eventPageSize,
      page: eventPage,
      search: eventSearch.trim() || undefined,
    }),
    placeholderData: keepPreviousData,
  })

  useEffect(() => {
    if (detailQuery.error) {
      toast.error(
        detailQuery.error instanceof Error
          ? detailQuery.error.message
          : "Failed to load agent details"
      )
    }
  }, [detailQuery.error])

  useEffect(() => {
    if (tasksQuery.error) {
      toast.error(
        tasksQuery.error instanceof Error ? tasksQuery.error.message : "Failed to load agent tasks"
      )
    }
  }, [tasksQuery.error])

  const drainMutation = useMutation({
    mutationFn: () => api.drainAgent(agentId),
    onSuccess: (res) => {
      toast.success(`Agent ${res.name} status: ${res.status}`)
      void queryClient.invalidateQueries({ queryKey: ["agents"] })
      void queryClient.invalidateQueries({ queryKey: queryKeys.overview })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Drain failed")
    },
  })

  const resumeMutation = useMutation({
    mutationFn: () => api.resumeAgent(agentId),
    onSuccess: (res) => {
      toast.success(`Agent ${res.name} resumed (${res.status})`)
      void queryClient.invalidateQueries({ queryKey: ["agents"] })
      void queryClient.invalidateQueries({ queryKey: queryKeys.overview })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Resume failed")
    },
  })

  const rotateMutation = useMutation({
    mutationFn: () => api.rotateAgentToken(agentId),
    onSuccess: (res) => {
      setIssued(res)
      toast.success("Agent token rotated")
      void queryClient.invalidateQueries({ queryKey: ["agents"] })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Token rotation failed")
    },
  })

  const pruneCacheMutation = useMutation({
    mutationFn: (scope: string) => api.pruneAgentCache(agentId, scope),
    onSuccess: (res) => {
      toast.success(`Cache prune queued (${res.command.scope}) — will run on next heartbeat`)
      setPruneOpen(false)
      void queryClient.invalidateQueries({ queryKey: ["agents"] })
      void queryClient.invalidateQueries({ queryKey: ["agents", agentId] })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Failed to queue cache prune")
    },
  })

  const deleteMutation = useMutation({
    mutationFn: () => api.deleteAgent(agentId),
    onSuccess: () => {
      toast.success(`Deleted agent ${detailQuery.data?.agent.name ?? ""}`)
      void queryClient.invalidateQueries({ queryKey: ["agents"] })
      void queryClient.invalidateQueries({ queryKey: queryKeys.overview })
      void navigate({ to: "/agents" })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Delete failed")
    },
  })

  const taskColumns: DataTableColumn<AgentTask>[] = useMemo(
    () => [
      {
        id: "runner_name",
        header: "Runner",
        sortable: true,
        isRowHeader: true,
        cell: (t) => <span className="font-mono text-[11px]">{t.runner_name}</span>,
      },
      {
        id: "repo_full_name",
        header: "Repository",
        sortable: true,
        cell: (t) => (
          <div>
            <span className="text-xs font-medium">{t.repo_full_name || "—"}</span>
            {t.is_fork_pr && (
              <Badge variant="destructive" className="ml-1.5 text-[10px]">
                Fork PR
              </Badge>
            )}
          </div>
        ),
      },
      {
        id: "build_profile",
        header: "Profile",
        cell: (t) => (
          <Badge variant="outline" className="capitalize text-[10px]">
            {t.build_profile || "standard"}
          </Badge>
        ),
      },
      {
        id: "status",
        header: "Status",
        sortable: true,
        cell: (t) => <StatusBadge status={t.status} />,
      },
      {
        id: "duration",
        header: "Duration",
        cell: (t) => {
          if (!t.completed_at || !t.claimed_at) return <span className="text-muted-foreground">—</span>
          const ms = new Date(t.completed_at).getTime() - new Date(t.claimed_at).getTime()
          return <span className="font-mono text-[11px]">{formatMS(ms)}</span>
        },
      },
      {
        id: "created_at",
        header: "Created",
        sortable: true,
        cell: (t) => (
          <span className="text-[11px] text-muted-foreground whitespace-nowrap">
            {new Date(t.created_at).toLocaleString()}
          </span>
        ),
      },
    ],
    []
  )

  const eventColumns: DataTableColumn<EventRecord>[] = useMemo(
    () => [
      {
        id: "occurred_at",
        header: "Time",
        isRowHeader: true,
        cell: (ev) => (
          <span className="font-mono text-[11px] text-muted-foreground whitespace-nowrap">
            {new Date(ev.occurred_at).toLocaleString()}
          </span>
        ),
      },
      {
        id: "event_type",
        header: "Event",
        cell: (ev) => <span className="font-mono text-[11px]">{ev.event_type}</span>,
      },
      {
        id: "severity",
        header: "Severity",
        cell: (ev) => <StatusBadge status={ev.severity} />,
      },
      {
        id: "message",
        header: "Message",
        cell: (ev) => (
          <span className="text-xs max-w-md truncate block" title={ev.message}>
            {ev.message || "—"}
          </span>
        ),
      },
    ],
    []
  )

  const detail = detailQuery.data

  if (detailQuery.isPending && !detail) {
    return (
      <div className="space-y-4">
        <Skeleton className="h-10 w-64" />
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          {Array.from({ length: 4 }).map((_, i) => (
            <Skeleton key={i} className="h-24 w-full" />
          ))}
        </div>
      </div>
    )
  }

  if (!detail) {
    return (
      <div className="space-y-4">
        <Link to="/agents" className="inline-flex items-center gap-1 text-xs text-primary hover:underline">
          <HugeiconsIcon icon={ArrowLeft01Icon} strokeWidth={2} className="size-3.5" />
          <span>Back to Agents</span>
        </Link>
        <Card>
          <CardContent className="p-6 text-xs text-muted-foreground">Agent not found.</CardContent>
        </Card>
      </div>
    )
  }

  const { agent, stats, metric_history } = detail
  const m = agent.metrics ?? {}
  const history = metric_history ?? []
  const labels = agent.labels ?? []
  const safeStats = stats ?? {
    total_tasks: 0,
    success_rate: 0,
    avg_duration_ms: 0,
    p95_duration_ms: 0,
    tasks_24h: 0,
  }
  const tasksTotal = tasksQuery.data?.total ?? 0
  const eventsTotal = eventsQuery.data?.total ?? 0

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <Link to="/agents" className="inline-flex items-center gap-1 text-xs text-primary hover:underline">
            <HugeiconsIcon icon={ArrowLeft01Icon} strokeWidth={2} className="size-3.5" />
            <span>Agents</span>
          </Link>
          <div className="flex flex-wrap items-center gap-2.5">
            <h1 className="font-heading text-xl font-semibold">{agent.name}</h1>
            <StatusBadge status={agent.status} />
            <Badge variant="secondary" className="capitalize text-[10px]">
              {agent.runtime}
            </Badge>
            {agent.sandbox_runtime && (
              <Badge variant="outline" className="font-mono text-[10px]">
                sandbox: {agent.sandbox_runtime}
              </Badge>
            )}
            {agent.pending_command?.id && (
              <Badge variant="secondary" className="font-mono text-[10px]">
                pruning cache ({agent.pending_command.scope ?? "all"})…
              </Badge>
            )}
          </div>
          <p className="text-xs text-muted-foreground font-mono">
            {agent.hostname || agent.token_prefix} · {agent.os}/{agent.arch} · v
            {agent.version || "dev"}
            {agent.pool_name ? ` · Pool: ${agent.pool_name}` : ""}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Select
            items={TELEMETRY_WINDOW_ITEMS}
            value={windowRange}
            onValueChange={(v) => setWindowRange(v || "1h")}
          >
            <SelectTrigger aria-label="Telemetry time window" className="h-8 w-28 text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="15m">Last 15m</SelectItem>
              <SelectItem value="1h">Last 1h</SelectItem>
              <SelectItem value="6h">Last 6h</SelectItem>
              <SelectItem value="24h">Last 24h</SelectItem>
            </SelectContent>
          </Select>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={detailQuery.isFetching}
            onClick={() => {
              void detailQuery.refetch()
              void tasksQuery.refetch()
              void eventsQuery.refetch()
            }}
          >
            <HugeiconsIcon icon={RefreshIcon} strokeWidth={2} />
            <span>{detailQuery.isFetching ? "Refreshing..." : "Refresh"}</span>
          </Button>
          {agent.status === "draining" || agent.status === "drained" ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={resumeMutation.isPending}
              onClick={() => resumeMutation.mutate()}
            >
              <HugeiconsIcon icon={PlayIcon} strokeWidth={2} />
              <span>Resume</span>
            </Button>
          ) : (
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={agent.status === "offline" || drainMutation.isPending}
              onClick={() => drainMutation.mutate()}
            >
              <HugeiconsIcon icon={PauseCircleIcon} strokeWidth={2} />
              <span>Drain</span>
            </Button>
          )}
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={agent.status === "offline" || pruneCacheMutation.isPending}
            onClick={() => setPruneOpen(true)}
          >
            <HugeiconsIcon icon={CleaningBucketIcon} strokeWidth={2} />
            <span>{agent.pending_command?.id ? "Prune Queued" : "Prune Cache"}</span>
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={rotateMutation.isPending}
            onClick={() => rotateMutation.mutate()}
          >
            <HugeiconsIcon icon={Key01Icon} strokeWidth={2} />
            <span>Rotate Token</span>
          </Button>
          <Button type="button" variant="destructive" size="sm" onClick={() => setDeleteOpen(true)}>
            <HugeiconsIcon icon={Delete02Icon} strokeWidth={2} />
            <span>Delete</span>
          </Button>
        </div>
      </div>

      {/* KPI Strip */}
      {!m.collected_at && (
        <div className="border border-dashed border-border bg-card/50 px-3 py-2 text-xs text-muted-foreground">
          Waiting for initial telemetry heartbeat from <span className="font-mono">{agent.name}</span>.
          Real-time CPU, RAM, Disk, and Load metrics appear automatically as heartbeats arrive.
        </div>
      )}
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <Card>
          <CardHeader className="pb-1">
            <CardDescription>CPU &amp; Load</CardDescription>
            <CardTitle className="text-2xl font-bold">
              {Number(m.cpu_usage_percent ?? 0).toFixed(1)}%
            </CardTitle>
          </CardHeader>
          <CardContent className="text-[11px] text-muted-foreground">
            {agent.cpu_count} vCPU · load {Number(m.load_avg_1 ?? 0).toFixed(2)} /{" "}
            {Number(m.load_avg_5 ?? 0).toFixed(2)}
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-1">
            <CardDescription>Memory</CardDescription>
            <CardTitle className="text-2xl font-bold">
              {Number(m.memory_usage_percent ?? 0).toFixed(1)}%
            </CardTitle>
          </CardHeader>
          <CardContent className="text-[11px] text-muted-foreground">
            {m.memory_used_mb ?? 0} MB / {m.memory_total_mb || agent.memory_mb || 0} MB
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-1">
            <CardDescription>Disk &amp; Cache</CardDescription>
            <CardTitle className="text-2xl font-bold">
              {Number(m.disk_usage_percent ?? 0).toFixed(1)}%
            </CardTitle>
          </CardHeader>
          <CardContent className="text-[11px] text-muted-foreground">
            {Number(m.disk_free_gb ?? 0).toFixed(1)} GB free · Cache{" "}
            {Number(m.cache_size_mb ?? 0).toLocaleString()} MB ({m.cache_hit_count ?? 0}/
            {(m.cache_hit_count ?? 0) + (m.cache_miss_count ?? 0)} hits)
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-1">
            <CardDescription>Task Throughput</CardDescription>
            <CardTitle className="text-2xl font-bold">
              {agent.active_jobs} / {agent.max_concurrency}
            </CardTitle>
          </CardHeader>
          <CardContent className="text-[11px] text-muted-foreground">
            {safeStats.total_tasks} tasks ({Number(safeStats.success_rate ?? 0).toFixed(0)}% pass) ·
            avg {formatMS(safeStats.avg_duration_ms)}
          </CardContent>
        </Card>
      </div>

      {/* TanStack Telemetry Charts */}
      <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">
        <MetricCard
          title="CPU Usage"
          unit="%"
          color="var(--chart-1)"
          points={history}
          metricKey="cpu_usage_percent"
        />
        <MetricCard
          title="Memory Usage"
          unit="%"
          color="var(--chart-2)"
          points={history}
          metricKey="memory_usage_percent"
        />
        <MetricCard
          title="Disk Usage"
          unit="%"
          color="var(--chart-3)"
          points={history}
          metricKey="disk_usage_percent"
        />
        <MetricCard
          title="Load Avg (1m)"
          unit=""
          color="var(--chart-4)"
          points={history}
          metricKey="load_avg_1"
        />
        <MetricCard
          title="Cache Storage"
          unit=" MB"
          color="var(--chart-5)"
          points={history}
          metricKey="cache_size_mb"
        />
        <MetricCard
          title="Cache Hit Rate"
          unit="%"
          color="#0ea5e9"
          points={history}
          metricKey="cache_hit_rate"
        />
      </div>

      {/* Cache & Docker Storage Breakdown */}
      <Card>
        <CardHeader className="flex flex-row items-center justify-between gap-3">
          <div>
            <CardTitle>Cache &amp; Docker Storage</CardTitle>
            <CardDescription>
              Persistent build caches, isolated DinD layers, image footprint, and reclaim controls.
            </CardDescription>
          </div>
          <Button
            type="button"
            variant="outline"
            size="xs"
            disabled={agent.status === "offline" || pruneCacheMutation.isPending}
            onClick={() => setPruneOpen(true)}
          >
            <HugeiconsIcon icon={CleaningBucketIcon} strokeWidth={2} />
            <span>{agent.pending_command?.id ? "Prune Queued" : "Prune Cache"}</span>
          </Button>
        </CardHeader>
        <CardContent className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4 text-xs">
          <div>
            <span className="text-muted-foreground block">Build / Repo / DinD Cache</span>
            <span className="font-mono">
              {Number(m.build_cache_size_mb ?? 0).toLocaleString()} MB /{" "}
              {Number(m.repo_cache_size_mb ?? 0).toLocaleString()} MB /{" "}
              {Number(m.dind_cache_size_mb ?? 0).toLocaleString()} MB
            </span>
          </div>
          <div>
            <span className="text-muted-foreground block">Docker Images &amp; BuildKit</span>
            <span className="font-mono">
              {Number(m.docker_images_mb ?? 0).toLocaleString()} MB ({m.docker_images_count ?? 0}{" "}
              imgs) · {Number(m.docker_build_cache_mb ?? 0).toLocaleString()} MB BK
            </span>
          </div>
          <div>
            <span className="text-muted-foreground block">Cache Hit Rate &amp; Volumes</span>
            <span className="font-mono">
              {Number(m.cache_hit_rate ?? 0).toFixed(1)}% ({m.cache_hit_count ?? 0}H /{" "}
              {m.cache_miss_count ?? 0}M) · {m.cache_volume_count ?? 0} vols ·{" "}
              {m.docker_containers_running ?? 0} running
            </span>
          </div>
          <div>
            <span className="text-muted-foreground block">Last Cache Prune</span>
            <span className="font-mono">
              {m.last_cache_prune_at
                ? `${new Date(m.last_cache_prune_at).toLocaleString()} (${m.last_cache_prune_freed_mb ?? 0} MB freed)`
                : "Never"}
            </span>
          </div>
        </CardContent>
      </Card>

      {/* Host Info */}
      <Card>
        <CardHeader>
          <CardTitle>Host Configuration &amp; Runtime</CardTitle>
        </CardHeader>
        <CardContent className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4 text-xs">
          <div>
            <span className="text-muted-foreground block">Token Prefix</span>
            <span className="font-mono">{agent.token_prefix}...</span>
          </div>
          <div>
            <span className="text-muted-foreground block">Agent / Host Uptime</span>
            <span className="font-mono">
              {formatDuration(m.uptime_sec)} / {formatDuration(m.host_uptime_sec)}
            </span>
          </div>
          <div>
            <span className="text-muted-foreground block">24h Tasks / P95 Duration</span>
            <span className="font-mono">
              {safeStats.tasks_24h} runs · p95 {formatMS(safeStats.p95_duration_ms)}
            </span>
          </div>
          <div>
            <span className="text-muted-foreground block">Labels</span>
            <div className="flex flex-wrap gap-1 mt-0.5">
              {labels.length === 0 ? (
                <span className="text-muted-foreground">Default</span>
              ) : (
                labels.map((l) => (
                  <Badge key={l} variant="secondary" className="font-mono text-[10px]">
                    {l}
                  </Badge>
                ))
              )}
            </div>
          </div>
        </CardContent>
      </Card>

      <Tabs defaultValue="tasks">
        <TabsList>
          <TabsTrigger value="tasks">Execution Tasks ({tasksTotal})</TabsTrigger>
          <TabsTrigger value="events">Agent Events ({eventsTotal})</TabsTrigger>
        </TabsList>

        <TabsContent value="tasks" className="pt-2">
          <DataTable
            id={`agent-tasks-${agent.id}`}
            caption="Tasks executed by this agent"
            data={tasksQuery.data?.items ?? []}
            columns={taskColumns}
            getRowId={(t) => t.id}
            loading={tasksQuery.isPending}
            fetching={tasksQuery.isFetching && !tasksQuery.isPending}
            emptyMessage="No tasks executed by this agent yet."
            searchValue={taskSearch}
            onSearchChange={(val) => {
              setTaskPage(1)
              setTaskSearch(val)
            }}
            searchPlaceholder="Search repository or runner..."
            filters={[
              {
                id: "status",
                label: "Status",
                searchable: true,
                value: taskStatus,
                onChange: (v) => {
                  setTaskPage(1)
                  setTaskStatus(v)
                },
                options: [
                  { label: "All statuses", value: "all" },
                  { label: "Running", value: "running" },
                  { label: "Claimed", value: "claimed" },
                  { label: "Completed", value: "completed" },
                  { label: "Failed", value: "failed" },
                  { label: "Cancelled", value: "cancelled" },
                ],
              },
            ]}
            sortBy={taskSortBy}
            sortDir={taskSortDir}
            onSortChange={(col, dir) => {
              setTaskPage(1)
              setTaskSortBy(col)
              setTaskSortDir(dir)
            }}
            pagination={{
              page: taskPage,
              pageSize: taskPageSize,
              total: tasksTotal,
              onPageChange: setTaskPage,
              onPageSizeChange: (n) => {
                setTaskPage(1)
                setTaskPageSize(n)
              },
            }}
          />
        </TabsContent>

        <TabsContent value="events" className="pt-2">
          <DataTable
            id={`agent-events-${agent.id}`}
            caption="EventStore records for this agent"
            data={eventsQuery.data?.items ?? []}
            columns={eventColumns}
            getRowId={(ev) => ev.id}
            loading={eventsQuery.isPending}
            fetching={eventsQuery.isFetching && !eventsQuery.isPending}
            emptyMessage="No events recorded for this agent yet."
            searchValue={eventSearch}
            onSearchChange={(val) => {
              setEventPage(1)
              setEventSearch(val)
            }}
            searchPlaceholder="Search agent events..."
            pagination={{
              page: eventPage,
              pageSize: eventPageSize,
              total: eventsTotal,
              onPageChange: setEventPage,
              onPageSizeChange: (n) => {
                setEventPage(1)
                setEventPageSize(n)
              },
            }}
          />
        </TabsContent>
      </Tabs>

      <Dialog open={Boolean(issued)} onOpenChange={(o) => !o && setIssued(null)}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>New Agent Token Issued</DialogTitle>
            <DialogDescription>Copy this token now—it will not be shown again.</DialogDescription>
          </DialogHeader>
          {issued && (
            <div className="space-y-2 text-xs">
              <div className="flex justify-end">
                <Button
                  type="button"
                  size="xs"
                  variant="outline"
                  onClick={() =>
                    void navigator.clipboard
                      .writeText(issued.token)
                      .then(() => toast.success("Copied token"))
                  }
                >
                  <HugeiconsIcon icon={Copy01Icon} strokeWidth={2} />
                  <span>Copy</span>
                </Button>
              </div>
              <pre className="overflow-x-auto border border-border bg-muted/50 p-2 font-mono text-[11px]">
                {issued.token}
              </pre>
            </div>
          )}
          <DialogFooter>
            <Button type="button" onClick={() => setIssued(null)}>
              Done
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={pruneOpen} onOpenChange={setPruneOpen}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Prune Cache on {agent.name}</DialogTitle>
            <DialogDescription>
              Queue a cache cleanup command executed on the agent’s next heartbeat. Actively leased
              volumes in running jobs are skipped safely.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3 text-xs">
            <Field>
              <FieldLabel htmlFor="agent-prune-scope">Cleanup Scope</FieldLabel>
              <Select value={pruneScope} onValueChange={(v) => setPruneScope(v || "all")}>
                <SelectTrigger id="agent-prune-scope" className="h-8 w-full text-xs">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {PRUNE_SCOPE_OPTIONS.map((opt) => (
                    <SelectItem key={opt.value} value={opt.value}>
                      {opt.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Field>
            <p className="border border-border bg-muted/40 px-2.5 py-2 text-[11px] text-muted-foreground">
              {PRUNE_SCOPE_OPTIONS.find((o) => o.value === pruneScope)?.description}
            </p>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setPruneOpen(false)}>
              Cancel
            </Button>
            <Button
              type="button"
              variant="destructive"
              disabled={pruneCacheMutation.isPending}
              onClick={() => pruneCacheMutation.mutate(pruneScope)}
            >
              {pruneCacheMutation.isPending ? "Queuing..." : "Queue Cache Prune"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete Agent?</AlertDialogTitle>
            <AlertDialogDescription>
              Revoke credentials and remove <strong>{agent.name}</strong> from Runway?
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction variant="destructive" onClick={() => deleteMutation.mutate()}>
              Delete Agent
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
