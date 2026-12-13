<script setup lang="ts">
import { computed } from 'vue'
import { t } from '../i18n'

interface ChartPoint {
  time: number
  value: number | null
}

interface ChartSeries {
  label: string
  color: string
  fill?: boolean
  points: ChartPoint[]
}

const props = withDefaults(
  defineProps<{
    series: ChartSeries[]
    windowMs: number
    max?: number | null
    minMax?: number
    maxGapMs?: number
    formatValue: (value: number) => string
  }>(),
  {
    max: null,
    minMax: 1,
    maxGapMs: 5000,
  },
)

const WIDTH = 1000
const HEIGHT = 180

const latestTime = computed(() => {
  let latest = 0
  for (const item of props.series) {
    for (const point of item.points) {
      if (point.time > latest) latest = point.time
    }
  }
  return latest || Date.now()
})

function niceCeil(value: number): number {
  if (!Number.isFinite(value) || value <= 0) return 1
  const exponent = Math.pow(10, Math.floor(Math.log10(value)))
  const fraction = value / exponent
  const nice = fraction <= 1 ? 1 : fraction <= 2 ? 2 : fraction <= 5 ? 5 : 10
  return nice * exponent
}

const yMax = computed(() => {
  if (props.max !== null) return props.max
  let max = props.minMax
  for (const item of props.series) {
    for (const point of item.points) {
      if (point.value !== null && point.value > max) max = point.value
    }
  }
  return niceCeil(Math.max(max * 1.1, props.minMax))
})

const yTicks = computed(() =>
  [yMax.value, yMax.value / 2, 0].map((value) => ({
    value,
    label: props.formatValue(value),
  })),
)

const xTicks = computed(() => {
  const minutes = props.windowMs / 60000
  return [1, 0.8, 0.6, 0.4, 0.2, 0].map((fraction) => {
    const ago = fraction * props.windowMs
    const label =
      fraction === 0
        ? t('common.now')
        : minutes <= 1
          ? `-${Math.round(ago / 1000)}s`
          : `-${Math.round(ago / 60000)}m`
    return { x: WIDTH - (ago / props.windowMs) * WIDTH, label }
  })
})

interface PathSeries {
  label: string
  color: string
  line: string
  area: string
}

const paths = computed<PathSeries[]>(() => {
  const end = latestTime.value
  const start = end - props.windowMs
  return props.series.map((item) => {
    const segments: { x: number; y: number }[][] = []
    let current: { x: number; y: number }[] = []
    let previousTime: number | null = null

    for (const point of item.points) {
      if (point.time < start) continue
      if (
        point.value === null ||
        (previousTime !== null && point.time - previousTime > props.maxGapMs)
      ) {
        if (current.length > 0) segments.push(current)
        current = []
      }
      if (point.value !== null) {
        current.push({
          x: WIDTH - ((end - point.time) / props.windowMs) * WIDTH,
          y: HEIGHT - (Math.min(point.value, yMax.value) / yMax.value) * HEIGHT,
        })
      }
      previousTime = point.time
    }
    if (current.length > 0) segments.push(current)

    const line = segments
      .map((segment) =>
        segment
          .map((point, index) => `${index === 0 ? 'M' : 'L'}${point.x.toFixed(1)} ${point.y.toFixed(1)}`)
          .join(' '),
      )
      .join(' ')
    const area = item.fill
      ? segments
          .filter((segment) => segment.length > 1)
          .map(
            (segment) =>
              `M${segment[0].x.toFixed(1)} ${HEIGHT} ` +
              segment
                .map((point) => `L${point.x.toFixed(1)} ${point.y.toFixed(1)}`)
                .join(' ') +
              ` L${segment[segment.length - 1].x.toFixed(1)} ${HEIGHT} Z`,
          )
          .join(' ')
      : ''

    return { label: item.label, color: item.color, line, area }
  })
})
</script>

<template>
  <div class="status-chart">
    <div class="chart-body">
      <div class="y-axis" aria-hidden="true">
        <span v-for="tick in yTicks" :key="tick.value">{{ tick.label }}</span>
      </div>
      <div class="plot">
        <svg :viewBox="`0 0 ${WIDTH} ${HEIGHT}`" preserveAspectRatio="none" aria-hidden="true">
          <line
            v-for="tick in [0, HEIGHT / 2, HEIGHT]"
            :key="tick"
            x1="0"
            :y1="tick"
            :x2="WIDTH"
            :y2="tick"
            class="grid"
            vector-effect="non-scaling-stroke"
          />
          <template v-for="item in paths" :key="item.label">
            <path v-if="item.area !== ''" :d="item.area" :fill="item.color" class="area" />
            <path
              :d="item.line"
              :stroke="item.color"
              class="line"
              vector-effect="non-scaling-stroke"
            />
          </template>
        </svg>
        <div class="x-axis" aria-hidden="true">
          <span v-for="tick in xTicks" :key="tick.label">{{ tick.label }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.status-chart {
  display: flex;
  flex: 1;
  min-height: 150px;
}

.chart-body {
  display: grid;
  flex: 1;
  grid-template-columns: auto minmax(0, 1fr);
  gap: 8px;
  min-height: 0;
}

.y-axis {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  align-items: flex-end;
  padding-bottom: 18px;
  color: var(--muted);
  font-size: 10.5px;
  font-variant-numeric: tabular-nums;
  line-height: 1;
  white-space: nowrap;
}

.plot {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
}

.plot svg {
  flex: 1;
  width: 100%;
  min-height: 0;
  overflow: visible;
}

.grid {
  stroke: var(--border-soft);
  stroke-width: 1;
}

.area {
  opacity: 0.15;
}

.line {
  fill: none;
  stroke-width: 2;
  stroke-linejoin: round;
}

.x-axis {
  display: flex;
  justify-content: space-between;
  height: 18px;
  padding-top: 4px;
  color: var(--muted);
  font-size: 10.5px;
  line-height: 1;
}
</style>
