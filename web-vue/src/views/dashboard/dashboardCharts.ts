export interface DashboardChartInstance {
  setOption: (option: unknown, opts?: boolean | { notMerge?: boolean; lazyUpdate?: boolean; replaceMerge?: string[] }) => void
  resize: () => void
  dispose: () => void
  clear?: () => void
}

interface DashboardCharts {
  init: (element: HTMLElement) => DashboardChartInstance
}

let loading: Promise<DashboardCharts> | null = null

export function loadDashboardCharts(): Promise<DashboardCharts> {
  if (loading) return loading
  loading = new Promise<DashboardCharts>((resolve, reject) => {
    const script = document.createElement('script')
    script.src = '/vendor/echarts/echarts.min.js'
    script.async = true
    const fail = () => {
      window.clearTimeout(timeout)
      script.onload = null
      script.onerror = null
      script.remove()
      reject(new Error('图表组件加载失败，请点击重新加载'))
    }
    const timeout = window.setTimeout(fail, 30000)
    script.onload = () => {
      const charts = (window as Window & { echarts?: DashboardCharts }).echarts
      if (!charts?.init) { fail(); return }
      window.clearTimeout(timeout)
      script.onload = null
      script.onerror = null
      resolve(charts)
    }
    script.onerror = fail
    document.head.appendChild(script)
  }).catch((error: unknown) => {
    loading = null
    throw error
  })
  return loading
}
