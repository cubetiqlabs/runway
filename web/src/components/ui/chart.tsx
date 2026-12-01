import React, { useMemo } from "react"
import { areaY, barY, colorLegend, defineChart, lineY, stack, type ChartTheme } from "@tanstack/charts"
import { Chart } from "@tanstack/charts/react"
import { tooltip } from "@tanstack/charts/tooltip"
import { scaleBand } from "@tanstack/charts/scales/band"
import { scaleLinear } from "@tanstack/charts/scales/linear"
import { scalePoint } from "@tanstack/charts/scales/point"
import { cn } from "@/lib/utils"
import type { EventVolumeBucket } from "@/lib/types"

export interface ChartConfig {
  [key: string]: {
    label: string
    color?: string
  }
}

export const RUNWAY_CHART_THEME: Partial<ChartTheme> = {
  foreground: "var(--muted-foreground)",
  muted: "var(--muted-foreground)",
  grid: "var(--border)",
  background: "var(--card)",
  palette: [
    "var(--chart-3)",
    "var(--chart-2)",
    "var(--chart-1)",
    "var(--chart-4)",
    "var(--chart-5)",
  ],
}

class ChartErrorBoundary extends React.Component<
  { height: number; message: string; className?: string; children: React.ReactNode },
  { hasError: boolean }
> {
  state = { hasError: false }

  static getDerivedStateFromError() {
    return { hasError: true }
  }

  componentDidUpdate(prevProps: { children: React.ReactNode }) {
    if (this.state.hasError && prevProps.children !== this.props.children) {
      this.setState({ hasError: false })
    }
  }

  render() {
    if (this.state.hasError) {
      return (
        <div
          style={{ height: this.props.height }}
          className={cn(
            "flex items-center justify-center border border-dashed border-border text-[11px] text-muted-foreground",
            this.props.className
          )}
        >
          {this.props.message}
        </div>
      )
    }
    return this.props.children
  }
}

export function ChartContainer({
  config,
  className,
  children,
}: {
  config?: ChartConfig
  className?: string
  children: React.ReactNode
}) {
  const styleVars = useMemo(() => {
    const vars: Record<string, string> = {}
    if (config) {
      for (const [key, item] of Object.entries(config)) {
        if (item.color) {
          vars[`--color-${key}`] = item.color
        }
      }
    }
    return vars as React.CSSProperties
  }, [config])

  return (
    <div
      data-slot="chart"
      style={styleVars}
      className={cn("w-full min-w-0 text-xs select-none", className)}
    >
      {children}
    </div>
  )
}

export interface TimeSeriesPoint {
  label: string
  value: number
}

export function AreaLineMetricChart({
  data,
  ariaLabel,
  color = "var(--chart-3)",
  height = 140,
  yLabel,
  emptyMessage = "Waiting for telemetry samples",
  className,
}: {
  data: readonly TimeSeriesPoint[]
  ariaLabel: string
  color?: string
  height?: number
  yLabel?: string
  emptyMessage?: string
  className?: string
}) {
  const definition = useMemo(() => {
    if (data.length === 0) return null
    const indexed = data.map((pt, idx) => ({
      idx,
      label: pt.label || `#${idx + 1}`,
      value: Number.isFinite(pt.value) ? pt.value : 0,
    }))
    return defineChart(
      {
        theme: RUNWAY_CHART_THEME,
        margin: { top: 8, right: 10, bottom: 20, left: 32 },
        marks: [
          areaY(indexed, {
            x: "idx",
            y: "value",
            fill: color,
            fillOpacity: 0.16,
          }),
          lineY(indexed, {
            x: "idx",
            y: "value",
            stroke: color,
            strokeWidth: 2,
            points: indexed.length <= 24,
          }),
        ],
        scales: {
          x: {
            scale: () => scalePoint<number>().padding(0.15),
            axis: {
              line: false,
              ticks: {
                line: false,
                format: (v: number) => indexed[Number(v)]?.label ?? String(v),
              },
              tickLabels: { thin: true, fontSize: 10 },
            },
          },
          y: {
            scale: scaleLinear,
            nice: true,
            grid: { stroke: "var(--border)", strokeOpacity: 0.6 },
            axis: {
              line: false,
              ticks: false,
              label: yLabel,
              tickLabels: { fontSize: 10 },
            },
          },
        },
      },
      { tooltip }
    )
  }, [data, color, yLabel])

  if (!definition) {
    return (
      <div
        style={{ height }}
        className={cn(
          "flex items-center justify-center border border-dashed border-border text-[11px] text-muted-foreground",
          className
        )}
      >
        {emptyMessage}
      </div>
    )
  }

  return (
    <ChartErrorBoundary height={height} message={emptyMessage} className={className}>
      <ChartContainer className={className}>
        <Chart definition={definition} height={height} ariaLabel={ariaLabel} />
      </ChartContainer>
    </ChartErrorBoundary>
  )
}

export interface CategoryBarDatum {
  category: string
  value: number
}

export function CategoryBarChart({
  data,
  ariaLabel,
  color = "var(--chart-2)",
  height = 190,
  yLabel,
  emptyMessage = "No chart data available",
  className,
}: {
  data: readonly CategoryBarDatum[]
  ariaLabel: string
  color?: string
  height?: number
  yLabel?: string
  emptyMessage?: string
  className?: string
}) {
  const definition = useMemo(() => {
    if (data.length === 0) return null
    const seen = new Map<string, number>()
    const safeData = data.map((d) => {
      const base = d.category || "—"
      const count = (seen.get(base) ?? 0) + 1
      seen.set(base, count)
      return {
        category: count > 1 ? `${base} (${count})` : base,
        value: Number.isFinite(d.value) ? d.value : 0,
      }
    })
    return defineChart(
      {
        theme: RUNWAY_CHART_THEME,
        margin: { top: 8, right: 10, bottom: 26, left: 36 },
        marks: [
          barY(safeData, {
            x: "category",
            y: "value",
            fill: color,
            fillOpacity: 0.85,
            maxThickness: 38,
            radius: [2, 2, 0, 0],
          }),
        ],
        scales: {
          x: {
            scale: () => scaleBand<string>().padding(0.28),
            axis: {
              line: { stroke: "var(--border)" },
              ticks: false,
              tickLabels: { thin: true, fontSize: 10 },
            },
          },
          y: {
            scale: scaleLinear,
            nice: true,
            grid: { stroke: "var(--border)", strokeOpacity: 0.6 },
            axis: {
              line: false,
              ticks: false,
              label: yLabel,
              tickLabels: { fontSize: 10 },
            },
          },
        },
      },
      { tooltip }
    )
  }, [data, color, yLabel])

  if (!definition) {
    return (
      <div
        style={{ height }}
        className={cn(
          "flex items-center justify-center border border-dashed border-border text-[11px] text-muted-foreground",
          className
        )}
      >
        {emptyMessage}
      </div>
    )
  }

  return (
    <ChartErrorBoundary height={height} message={emptyMessage} className={className}>
      <ChartContainer className={className}>
        <Chart definition={definition} height={height} ariaLabel={ariaLabel} />
      </ChartContainer>
    </ChartErrorBoundary>
  )
}

const EVENT_CATEGORY_META: Record<string, { label: string; color: string }> = {
  webhook: { label: "Webhooks", color: "var(--chart-1)" },
  audit: { label: "Audit", color: "var(--chart-2)" },
  runner_log: { label: "Runner Logs", color: "var(--chart-3)" },
  runner_lifecycle: { label: "Runner Lifecycle", color: "var(--chart-4)" },
  job_lifecycle: { label: "Job Lifecycle", color: "var(--chart-5)" },
  agent_lifecycle: { label: "Agent Lifecycle", color: "#0ea5e9" },
  agent_metric: { label: "Agent Metrics", color: "#8b5cf6" },
  system: { label: "System", color: "#f59e0b" },
}

const FALLBACK_SERIES_COLORS = [
  "var(--chart-1)",
  "var(--chart-2)",
  "var(--chart-3)",
  "var(--chart-4)",
  "var(--chart-5)",
]

function formatBucketTimestamp(iso: string, bucketSeconds = 3600): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  if (bucketSeconds >= 86400) {
    return d.toLocaleDateString([], { month: "short", day: "numeric" })
  }
  if (bucketSeconds >= 21600) {
    return d.toLocaleDateString([], { month: "short", day: "numeric", hour: "2-digit" })
  }
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
}

export function getEventCategoryLabel(category: string): string {
  return EVENT_CATEGORY_META[category]?.label ?? category.replace(/_/g, " ")
}

export function getEventCategoryColor(category: string, index = 0): string {
  return EVENT_CATEGORY_META[category]?.color ?? FALLBACK_SERIES_COLORS[index % FALLBACK_SERIES_COLORS.length]
}

export function EventVolumeHistoryChart({
  timeline,
  bucketSeconds = 3600,
  selectedCategories,
  ariaLabel,
  height = 220,
  emptyMessage = "No historical event buckets available",
  className,
}: {
  timeline: readonly EventVolumeBucket[]
  bucketSeconds?: number
  selectedCategories?: readonly string[]
  ariaLabel: string
  height?: number
  emptyMessage?: string
  className?: string
}) {
  const { definition, hasBars } = useMemo(() => {
    if (!timeline || timeline.length === 0) {
      return { definition: null, hasBars: false }
    }

    const catTotals = new Map<string, number>()
    for (const bucket of timeline) {
      for (const [cat, count] of Object.entries(bucket.by_category ?? {})) {
        if (selectedCategories && selectedCategories.length > 0 && !selectedCategories.includes(cat)) {
          continue
        }
        if (count > 0) {
          catTotals.set(cat, (catTotals.get(cat) ?? 0) + count)
        }
      }
    }

    const orderedCats = Array.from(catTotals.entries())
      .sort((a, b) => b[1] - a[1])
      .map(([cat]) => cat)

    if (orderedCats.length === 0) {
      return { definition: null, hasBars: false }
    }

    const labels = timeline.map((b) => formatBucketTimestamp(b.timestamp, bucketSeconds))
    const rows: Array<{ idx: number; label: string; category: string; value: number }> = []
    timeline.forEach((bucket, idx) => {
      for (const cat of orderedCats) {
        const val = Number(bucket.by_category?.[cat] ?? 0)
        rows.push({
          idx,
          label: labels[idx],
          category: getEventCategoryLabel(cat),
          value: Number.isFinite(val) && val > 0 ? val : 0,
        })
      }
    })

    const domain = orderedCats.map(getEventCategoryLabel)
    const range = orderedCats.map((cat, idx) => getEventCategoryColor(cat, idx))

    const def = defineChart(
      {
        theme: RUNWAY_CHART_THEME,
        margin: { top: 10, right: 12, bottom: 26, left: 40 },
        marks: [
          barY(rows, {
            x: "idx",
            y: "value",
            z: "category",
            color: "category",
            layout: stack(),
            fillOpacity: 0.9,
            maxThickness: 28,
            radius: { end: 2, stack: "outer" },
          }),
        ],
        scales: {
          x: {
            scale: () => scaleBand<number>().padding(0.24),
            axis: {
              line: { stroke: "var(--border)" },
              ticks: {
                line: false,
                format: (v: number) => labels[Number(v)] ?? "",
              },
              tickLabels: { thin: true, fontSize: 10 },
            },
          },
          y: {
            scale: scaleLinear,
            nice: true,
            grid: { stroke: "var(--border)", strokeOpacity: 0.6 },
            axis: {
              line: false,
              ticks: false,
              tickLabels: { fontSize: 10 },
            },
          },
        },
        color: {
          domain,
          range,
          legend: colorLegend(),
        },
      },
      { tooltip }
    )

    return { definition: def, hasBars: true }
  }, [timeline, bucketSeconds, selectedCategories])

  if (!definition || !hasBars) {
    return (
      <div
        style={{ height }}
        className={cn(
          "flex items-center justify-center border border-dashed border-border text-[11px] text-muted-foreground",
          className
        )}
      >
        {emptyMessage}
      </div>
    )
  }

  return (
    <ChartErrorBoundary height={height} message={emptyMessage} className={className}>
      <ChartContainer className={className}>
        <Chart definition={definition} height={height} ariaLabel={ariaLabel} />
      </ChartContainer>
    </ChartErrorBoundary>
  )
}
