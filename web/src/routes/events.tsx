import { useEffect, useMemo, useState } from "react"
import { createFileRoute } from "@tanstack/react-router"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { HugeiconsIcon } from "@hugeicons/react"
import { RefreshIcon, ViewIcon, Delete02Icon } from "@hugeicons/core-free-icons"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import {
  CategoryBarChart,
  EventVolumeHistoryChart,
  getEventCategoryColor,
  getEventCategoryLabel,
} from "@/components/ui/chart"
import { Field, FieldLabel } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { DataTable, type DataTableColumn, type SortDirection } from "@/components/data-table"
import { StatusBadge } from "@/components/status-badge"
import { api } from "@/lib/api"
import { eventsQueryOptions, eventSummaryQueryOptions } from "@/lib/query"
import { useAppSelector } from "@/lib/store"
import type { EventRecord } from "@/lib/types"
import { toast } from "sonner"

export const Route = createFileRoute("/events")({
  component: EventsPage,
})

const EVENT_WINDOW_ITEMS: Record<string, string> = {
  "15m": "Last 15m",
  "1h": "Last 1h",
  "6h": "Last 6h",
  "24h": "Last 24h",
  "7d": "Last 7d",
  "30d": "Last 30d",
  all: "All time",
}

const EVENT_CATEGORIES: Array<{ value: string; label: string }> = [
  { value: "all", label: "All categories" },
  { value: "webhook", label: "Webhooks" },
  { value: "audit", label: "Audit Logs" },
  { value: "runner_log", label: "Runner Logs" },
  { value: "runner_lifecycle", label: "Runner Lifecycle" },
  { value: "job_lifecycle", label: "Job Lifecycle" },
  { value: "agent_lifecycle", label: "Agent Lifecycle" },
  { value: "agent_metric", label: "Agent Metrics" },
  { value: "system", label: "System" },
]

function EventsPage() {
  const queryClient = useQueryClient()
  const livePolling = useAppSelector((s) => s.livePolling)

  const [page, setPage] = useState(1)
  const [cursor, setCursor] = useState<string | undefined>(undefined)
  const [pageSize, setPageSize] = useState(25)
  const [search, setSearch] = useState("")
  const [category, setCategory] = useState("all")
  const [severity, setSeverity] = useState("all")
  const [windowRange, setWindowRange] = useState("24h")
  const [chartMode, setChartMode] = useState<"history" | "totals">("history")
  const [sortBy, setSortBy] = useState("occurred_at")
  const [sortDir, setSortDir] = useState<SortDirection>("desc")
  const [selectedEvent, setSelectedEvent] = useState<EventRecord | null>(null)

  const [pruneOpen, setPruneOpen] = useState(false)
  const [pruneAll, setPruneAll] = useState(false)
  const [pruneDays, setPruneDays] = useState("30")
  const [pruneCategory, setPruneCategory] = useState("all")
  const [pruneSeverity, setPruneSeverity] = useState("all")

  const queryParams = useMemo(
    () => ({
      limit: pageSize,
      page,
      cursor: sortBy === "occurred_at" ? cursor : undefined,
      category,
      severity,
      window: windowRange,
      search: search.trim() || undefined,
      sort_by: sortBy,
      sort_dir: sortDir,
    }),
    [pageSize, page, cursor, category, severity, windowRange, search, sortBy, sortDir]
  )

  const eventsQuery = useQuery({
    ...eventsQueryOptions(queryParams),
    placeholderData: keepPreviousData,
    refetchInterval: livePolling ? 15_000 : false,
  })

  const summaryQuery = useQuery({
    ...eventSummaryQueryOptions(windowRange),
    placeholderData: keepPreviousData,
    refetchInterval: livePolling ? 15_000 : false,
  })

  useEffect(() => {
    if (eventsQuery.error) {
      toast.error(
        eventsQuery.error instanceof Error ? eventsQuery.error.message : "Failed to load EventStore"
      )
    }
  }, [eventsQuery.error])

  const pruneMutation = useMutation({
    mutationFn: () => {
      const days = Math.max(1, Math.floor(Number(pruneDays) || 30))
      return api.pruneEvents({
        all: pruneAll || undefined,
        older_than_days: pruneAll ? undefined : days,
        category: pruneCategory !== "all" ? pruneCategory : undefined,
        severity: pruneSeverity !== "all" ? pruneSeverity : undefined,
      })
    },
    onSuccess: (res) => {
      toast.success(
        res.all
          ? `Reset event history (${res.deleted.toLocaleString()} events removed)`
          : `Pruned ${res.deleted.toLocaleString()} historical events`
      )
      setPruneOpen(false)
      setPage(1)
      setCursor(undefined)
      void queryClient.invalidateQueries({ queryKey: ["events"] })
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : "Failed to prune event logs")
    },
  })

  const summary = summaryQuery.data

  const categoryTotals = useMemo(() => {
    if (!summary?.by_category) return []
    return Object.entries(summary.by_category)
      .sort((a, b) => b[1] - a[1])
      .map(([cat, count], idx) => ({
        raw: cat,
        label: getEventCategoryLabel(cat),
        color: getEventCategoryColor(cat, idx),
        value: count,
      }))
  }, [summary?.by_category])

  const categoryChartData = useMemo(
    () =>
      categoryTotals.map((item) => ({
        category: item.label,
        value: item.value,
      })),
    [categoryTotals]
  )

  const columns: DataTableColumn<EventRecord>[] = useMemo(
    () => [
      {
        id: "occurred_at",
        header: "Occurred At",
        sortable: true,
        isRowHeader: true,
        cell: (ev) => (
          <span className="font-mono text-[11px] text-muted-foreground whitespace-nowrap">
            {new Date(ev.occurred_at).toLocaleString()}
          </span>
        ),
      },
      {
        id: "category",
        header: "Category",
        sortable: true,
        cell: (ev) => (
          <Badge variant="secondary" className="font-mono text-[10px]">
            {ev.category}
          </Badge>
        ),
      },
      {
        id: "event_type",
        header: "Event Type",
        sortable: true,
        cell: (ev) => <span className="font-mono text-[11px]">{ev.event_type}</span>,
      },
      {
        id: "severity",
        header: "Severity",
        sortable: true,
        cell: (ev) => <StatusBadge status={ev.severity} />,
      },
      {
        id: "resource_type",
        header: "Resource",
        sortable: true,
        cell: (ev) => (
          <span className="font-mono text-[11px] text-muted-foreground">
            {ev.resource_type ? `${ev.resource_type}:${ev.resource_id}` : "—"}
          </span>
        ),
      },
      {
        id: "repo_full_name",
        header: "Repository",
        sortable: true,
        defaultVisible: true,
        cell: (ev) => <span className="text-xs">{ev.repo_full_name || "—"}</span>,
      },
      {
        id: "duration_ms",
        header: "Duration",
        sortable: true,
        sortType: "number",
        defaultVisible: false,
        cell: (ev) => (
          <span className="font-mono text-[11px] text-muted-foreground">
            {ev.duration_ms > 0 ? `${ev.duration_ms} ms` : "—"}
          </span>
        ),
      },
      {
        id: "message",
        header: "Message",
        cell: (ev) => (
          <span className="text-xs max-w-xs truncate block" title={ev.message}>
            {ev.message || "—"}
          </span>
        ),
      },
      {
        id: "actions",
        header: "Inspect",
        hideable: false,
        cell: (ev) => (
          <Button type="button" size="xs" variant="outline" onClick={() => setSelectedEvent(ev)}>
            <HugeiconsIcon icon={ViewIcon} strokeWidth={2} />
            <span>JSON</span>
          </Button>
        ),
      },
    ],
    []
  )

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="font-heading text-xl font-semibold">Event Store Explorer</h1>
          <p className="text-xs text-muted-foreground">
            Unified, high-throughput event stream across webhooks, audit logs, runner logs, and agent telemetry.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Select
            items={EVENT_WINDOW_ITEMS}
            value={windowRange}
            onValueChange={(v) => {
              setPage(1)
              setCursor(undefined)
              setWindowRange(v || "24h")
            }}
          >
            <SelectTrigger aria-label="Event time window" className="h-8 w-28 text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="15m">Last 15m</SelectItem>
              <SelectItem value="1h">Last 1h</SelectItem>
              <SelectItem value="6h">Last 6h</SelectItem>
              <SelectItem value="24h">Last 24h</SelectItem>
              <SelectItem value="7d">Last 7d</SelectItem>
              <SelectItem value="30d">Last 30d</SelectItem>
              <SelectItem value="all">All time</SelectItem>
            </SelectContent>
          </Select>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setPruneOpen(true)}
          >
            <HugeiconsIcon icon={Delete02Icon} strokeWidth={2} />
            <span>Prune History</span>
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={eventsQuery.isFetching || summaryQuery.isFetching}
            onClick={() => {
              void eventsQuery.refetch()
              void summaryQuery.refetch()
            }}
          >
            <HugeiconsIcon icon={RefreshIcon} strokeWidth={2} />
            <span>{eventsQuery.isFetching ? "Refreshing..." : "Refresh"}</span>
          </Button>
        </div>
      </div>

      {summary && (
        <div className="space-y-3">
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <Card>
              <CardHeader className="pb-1">
                <CardDescription>Storage Backend</CardDescription>
                <CardTitle className="text-xl font-bold capitalize">{summary.driver}</CardTitle>
              </CardHeader>
              <CardContent className="text-[11px] text-muted-foreground">
                Total in window: {summary.total_events.toLocaleString()}
              </CardContent>
            </Card>

            <Card>
              <CardHeader className="pb-1">
                <CardDescription>Webhooks &amp; Audits</CardDescription>
                <CardTitle className="text-xl font-bold">
                  {(
                    (summary.by_category?.webhook ?? 0) + (summary.by_category?.audit ?? 0)
                  ).toLocaleString()}
                </CardTitle>
              </CardHeader>
              <CardContent className="text-[11px] text-muted-foreground">
                {summary.by_category?.webhook ?? 0} webhooks · {summary.by_category?.audit ?? 0}{" "}
                audits
              </CardContent>
            </Card>

            <Card>
              <CardHeader className="pb-1">
                <CardDescription>Runner Logs &amp; Metrics</CardDescription>
                <CardTitle className="text-xl font-bold">
                  {(
                    (summary.by_category?.runner_log ?? 0) +
                    (summary.by_category?.agent_metric ?? 0)
                  ).toLocaleString()}
                </CardTitle>
              </CardHeader>
              <CardContent className="text-[11px] text-muted-foreground">
                {summary.by_category?.runner_log ?? 0} logs ·{" "}
                {summary.by_category?.agent_metric ?? 0} metrics
              </CardContent>
            </Card>

            <Card>
              <CardHeader className="pb-1">
                <CardDescription>Ingestion Pipeline</CardDescription>
                <CardTitle className="text-xl font-bold">
                  {summary.ingestion.flushed.toLocaleString()} flushed
                </CardTitle>
              </CardHeader>
              <CardContent className="text-[11px] text-muted-foreground">
                Queue {summary.ingestion.queue_depth}/{summary.ingestion.buffer_capacity} ·{" "}
                {summary.ingestion.dropped} dropped · {summary.by_severity?.error ?? 0} errors
              </CardContent>
            </Card>
          </div>

          {(categoryChartData.length > 0 || (summary.timeline?.length ?? 0) > 0) && (
            <Card>
              <CardHeader className="pb-2">
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div>
                    <CardTitle>Event Volume by Category</CardTitle>
                    <CardDescription>
                      {chartMode === "history"
                        ? `Historical volume over time (${EVENT_WINDOW_ITEMS[windowRange] ?? windowRange})`
                        : `Total distribution across streams (${EVENT_WINDOW_ITEMS[windowRange] ?? windowRange})`}
                    </CardDescription>
                  </div>
                  <div className="inline-flex border border-border bg-muted/40 p-0.5 text-[11px]">
                    <button
                      type="button"
                      onClick={() => setChartMode("history")}
                      className={`px-2 py-1 transition-colors ${
                        chartMode === "history"
                          ? "bg-background text-foreground font-medium shadow-xs"
                          : "text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      Historical
                    </button>
                    <button
                      type="button"
                      onClick={() => setChartMode("totals")}
                      className={`px-2 py-1 transition-colors ${
                        chartMode === "totals"
                          ? "bg-background text-foreground font-medium shadow-xs"
                          : "text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      Totals
                    </button>
                  </div>
                </div>
                {categoryTotals.length > 0 && (
                  <div className="flex flex-wrap gap-1.5 pt-1">
                    {categoryTotals.map((item) => {
                      const active = category === item.raw
                      return (
                        <button
                          key={item.raw}
                          type="button"
                          onClick={() => {
                            setPage(1)
                            setCursor(undefined)
                            setCategory((prev) => (prev === item.raw ? "all" : item.raw))
                          }}
                          className={`inline-flex items-center gap-1.5 border px-2 py-0.5 text-[10px] font-mono transition-colors ${
                            active
                              ? "border-primary bg-primary/10 text-foreground"
                              : "border-border bg-background/60 text-muted-foreground hover:text-foreground"
                          }`}
                        >
                          <span
                            className="size-2 shrink-0"
                            style={{ backgroundColor: item.color }}
                          />
                          <span>{item.label}</span>
                          <span className="font-semibold text-foreground">
                            {item.value.toLocaleString()}
                          </span>
                        </button>
                      )
                    })}
                  </div>
                )}
              </CardHeader>
              <CardContent>
                {chartMode === "history" ? (
                  <EventVolumeHistoryChart
                    timeline={summary.timeline ?? []}
                    bucketSeconds={summary.bucket_seconds ?? 3600}
                    selectedCategories={category !== "all" ? [category] : undefined}
                    ariaLabel="Historical event volume by category chart"
                    height={210}
                  />
                ) : (
                  <CategoryBarChart
                    data={categoryChartData}
                    ariaLabel="Event volume by category bar chart"
                    color="var(--chart-3)"
                    height={190}
                  />
                )}
              </CardContent>
            </Card>
          )}
        </div>
      )}

      <DataTable
        id="events-table"
        caption="EventStore unified event stream"
        data={eventsQuery.data?.items ?? []}
        columns={columns}
        getRowId={(ev) => ev.id}
        loading={eventsQuery.isPending}
        fetching={eventsQuery.isFetching && !eventsQuery.isPending}
        emptyMessage="No events match the current filters."
        searchValue={search}
        onSearchChange={(val) => {
          setPage(1)
          setCursor(undefined)
          setSearch(val)
        }}
        searchPlaceholder="Search event type, message, actor, repo..."
        filters={[
          {
            id: "category",
            label: "Category",
            searchable: true,
            value: category,
            onChange: (v) => {
              setPage(1)
              setCursor(undefined)
              setCategory(v)
            },
            options: [
              { label: "All categories", value: "all" },
              { label: "Webhooks", value: "webhook" },
              { label: "Audit Logs", value: "audit" },
              { label: "Runner Logs", value: "runner_log" },
              { label: "Runner Lifecycle", value: "runner_lifecycle" },
              { label: "Job Lifecycle", value: "job_lifecycle" },
              { label: "Agent Lifecycle", value: "agent_lifecycle" },
              { label: "Agent Metrics", value: "agent_metric" },
              { label: "System", value: "system" },
            ],
          },
          {
            id: "severity",
            label: "Severity",
            searchable: true,
            value: severity,
            onChange: (v) => {
              setPage(1)
              setCursor(undefined)
              setSeverity(v)
            },
            options: [
              { label: "All severities", value: "all" },
              { label: "Info", value: "info" },
              { label: "Warn", value: "warn" },
              { label: "Error", value: "error" },
            ],
          },
        ]}
        onResetFilters={() => {
          setPage(1)
          setCursor(undefined)
          setSearch("")
          setCategory("all")
          setSeverity("all")
          setWindowRange("24h")
        }}
        sortBy={sortBy}
        sortDir={sortDir}
        onSortChange={(col, dir) => {
          setPage(1)
          setCursor(undefined)
          setSortBy(col)
          setSortDir(dir)
        }}
        pagination={{
          page,
          pageSize,
          total: eventsQuery.data?.total ?? 0,
          onPageChange: (nextPage) => {
            if (sortBy === "occurred_at") {
              if (nextPage === 1) {
                setCursor(undefined)
              } else if (nextPage === page + 1 && eventsQuery.data?.next_cursor) {
                setCursor(eventsQuery.data.next_cursor)
              } else if (nextPage === page - 1 && eventsQuery.data?.prev_cursor) {
                setCursor(eventsQuery.data.prev_cursor)
              } else {
                setCursor(undefined)
              }
            } else {
              setCursor(undefined)
            }
            setPage(nextPage)
          },
          onPageSizeChange: (n) => {
            setPage(1)
            setCursor(undefined)
            setPageSize(n)
          },
        }}
      />

      <Dialog open={Boolean(selectedEvent)} onOpenChange={(o) => !o && setSelectedEvent(null)}>
        <DialogContent className="sm:max-w-2xl max-h-[85dvh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle className="font-mono text-sm">{selectedEvent?.event_type}</DialogTitle>
            <DialogDescription>
              {selectedEvent?.category} ·{" "}
              {selectedEvent ? new Date(selectedEvent.occurred_at).toLocaleString() : ""}
            </DialogDescription>
          </DialogHeader>
          {selectedEvent && (
            <div className="space-y-3 text-xs">
              <div className="grid gap-2 sm:grid-cols-2 border border-border p-3">
                <div>
                  <span className="text-muted-foreground block">Actor</span>
                  <span className="font-mono">{selectedEvent.actor_label || "system"}</span>
                </div>
                <div>
                  <span className="text-muted-foreground block">Resource</span>
                  <span className="font-mono">
                    {selectedEvent.resource_type}:{selectedEvent.resource_id}
                  </span>
                </div>
                <div>
                  <span className="text-muted-foreground block">Correlation ID</span>
                  <span className="font-mono break-all">
                    {selectedEvent.correlation_id || "—"}
                  </span>
                </div>
                <div>
                  <span className="text-muted-foreground block">Repository / IP</span>
                  <span className="font-mono">
                    {selectedEvent.repo_full_name || "—"} · {selectedEvent.ip_address || "—"}
                  </span>
                </div>
              </div>
              {selectedEvent.message && (
                <div>
                  <span className="text-muted-foreground block mb-1">Message</span>
                  <div className="border border-border bg-muted/30 p-2 font-mono text-[11px] break-all">
                    {selectedEvent.message}
                  </div>
                </div>
              )}
              <div>
                <span className="text-muted-foreground block mb-1">Payload</span>
                <pre className="overflow-x-auto border border-border bg-muted/50 p-3 font-mono text-[11px]">
                  {JSON.stringify(selectedEvent.payload, null, 2)}
                </pre>
              </div>
            </div>
          )}
          <DialogFooter>
            <Button type="button" onClick={() => setSelectedEvent(null)}>
              Close
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={pruneOpen} onOpenChange={setPruneOpen}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Prune Historical Event Logs</DialogTitle>
            <DialogDescription>
              Permanently delete older events from EventStore ({summary?.driver ?? "postgres"}) to
              reclaim database space.
            </DialogDescription>
          </DialogHeader>
          <form
            onSubmit={(e) => {
              e.preventDefault()
              e.stopPropagation()
              pruneMutation.mutate()
            }}
            className="space-y-3 text-xs"
          >
            <div className="space-y-1.5">
              <FieldLabel htmlFor="prune-days">Retention Cutoff</FieldLabel>
              <div className="flex flex-wrap gap-1.5">
                {["1", "7", "30", "90"].map((d) => (
                  <Button
                    key={d}
                    type="button"
                    size="xs"
                    variant={!pruneAll && pruneDays === d ? "default" : "outline"}
                    onClick={() => {
                      setPruneAll(false)
                      setPruneDays(d)
                    }}
                  >
                    Older than {d}d
                  </Button>
                ))}
                <Button
                  type="button"
                  size="xs"
                  variant={pruneAll ? "destructive" : "outline"}
                  onClick={() => setPruneAll(true)}
                >
                  Reset All Events
                </Button>
              </div>
              {!pruneAll && (
                <Input
                  id="prune-days"
                  inputMode="numeric"
                  value={pruneDays}
                  onChange={(e) => {
                    setPruneAll(false)
                    setPruneDays(e.target.value)
                  }}
                  placeholder="30"
                />
              )}
            </div>

            <div className="grid gap-3 sm:grid-cols-2">
              <Field>
                <FieldLabel htmlFor="prune-cat">Category Scope</FieldLabel>
                <Select
                  value={pruneCategory}
                  onValueChange={(v) => setPruneCategory(v || "all")}
                >
                  <SelectTrigger id="prune-cat" className="h-8 w-full text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {EVENT_CATEGORIES.map((c) => (
                      <SelectItem key={c.value} value={c.value}>
                        {c.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </Field>
              <Field>
                <FieldLabel htmlFor="prune-sev">Severity Scope</FieldLabel>
                <Select
                  value={pruneSeverity}
                  onValueChange={(v) => setPruneSeverity(v || "all")}
                >
                  <SelectTrigger id="prune-sev" className="h-8 w-full text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="all">All severities</SelectItem>
                    <SelectItem value="info">Info</SelectItem>
                    <SelectItem value="warn">Warn</SelectItem>
                    <SelectItem value="error">Error</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
            </div>

            <p className="border border-destructive/30 bg-destructive/5 px-2.5 py-2 text-[11px] text-muted-foreground">
              {pruneAll ? (
                <>
                  <strong className="text-foreground">All events</strong> matching the selected scope
                  will be permanently deleted (unfiltered resets truncate the event table immediately
                  to reclaim PostgreSQL/ClickHouse disk space).
                </>
              ) : (
                <>
                  Events older than{" "}
                  <strong className="text-foreground">
                    {Math.max(1, Math.floor(Number(pruneDays) || 30))} day(s)
                  </strong>{" "}
                  matching the selected scope will be permanently removed.
                </>
              )}{" "}
              An audit log of this action will be retained.
            </p>

            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => setPruneOpen(false)}>
                Cancel
              </Button>
              <Button type="submit" variant="destructive" disabled={pruneMutation.isPending}>
                {pruneMutation.isPending
                  ? "Pruning..."
                  : pruneAll
                    ? "Reset All Event Logs"
                    : "Prune Event Logs"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </div>
  )
}
