<script setup>
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

const language = ref(localStorage.getItem('ops_language') || 'zh')
const theme = ref(localStorage.getItem('ops_theme') || 'system')
const page = ref('overview')
const sessionToken = ref(sessionStorage.getItem('ops_token') || '')
const loginToken = ref('')
const data = ref(null)
const metric = ref(null)
const backups = ref([])
const error = ref('')
const feedback = ref('')
const busy = ref(false)
const dialog = ref('')
const selected = ref(null)
const settings = ref(null)
const configurations = ref({})
const configs = ref({})
const tag = ref('')
const deployAt = ref('')
const importType = ref('url')
const importFields = ref({})
const tokenName = ref('')
const issuedToken = ref('')
const logText = ref('')
const logSource = ref('')
const logBuildId = ref('')
const recoveryImage = ref('')
const adoptTag = ref('v0.2.25')
const adoptInspection = ref(null)
const t = (zh, en) => language.value === 'zh' ? zh : en
const nav = computed(() => [
  ['overview', '◫', t('概览', 'Overview')],
  ['plugins', '◇', t('插件', 'Plugins')],
  ['builds', '▤', t('构建', 'Builds')],
  ['deployments', '↑', t('部署', 'Deployments')],
  ['operations', '◎', t('运维', 'Operations')],
  ['settings', '⚙', t('设置', 'Settings')],
])
const status = computed(() => data.value?.state || {})
const integration = computed(() => data.value?.integration || {})
const builds = computed(() => data.value?.builds || [])
const plugins = computed(() => Object.values(status.value.plugins || {}))
const activeBuild = computed(() => status.value.builds?.[status.value.active_build])
const deployments = computed(() => [...(status.value.deployments || [])].reverse())
const latest = computed(() => status.value.official?.tag || '—')
const current = computed(() => activeBuild.value?.lock.release.tag || status.value.adoption?.tag || '—')
const running = computed(() => metric.value?.healthy === true)
const countEnabled = computed(() => plugins.value.filter(plugin => plugin.enabled).length)
const statuses = {
  in_progress: ['执行中', 'In progress'], completed: ['已结束', 'Completed'], success: ['成功', 'Success'], failure: ['失败', 'Failure'], queued: ['等待中', 'Queued'], cancelled: ['已取消', 'Cancelled'], dispatching: ['触发中', 'Dispatching'], running: ['运行中', 'Running'],
  succeeded: ['成功', 'Succeeded'], failed: ['失败', 'Failed'], blocked: ['已阻止', 'Blocked'],
  preparing: ['备份及准备', 'Preparing'], changing: ['部署中', 'Deploying'], rolled_back: ['已回滚', 'Rolled back'],
  recovery_required: ['需要恢复', 'Recovery required'],
}
const label = value => statuses[value] ? t(...statuses[value]) : value
const short = value => value?.slice(0, 12) || '—'
const datetime = value => value ? new Intl.DateTimeFormat(language.value === 'zh' ? 'zh-CN' : 'en', {
  dateStyle: 'medium', timeStyle: 'short', timeZone: status.value.settings?.timezone || 'Asia/Taipei',
}).format(new Date(value)) : '—'

watch(theme, value => {
  document.documentElement.dataset.theme = value
  localStorage.setItem('ops_theme', value)
}, { immediate: true })
watch(language, value => {
  document.documentElement.lang = value === 'zh' ? 'zh-Hans' : 'en'
  localStorage.setItem('ops_language', value)
}, { immediate: true })

async function api(path, method = 'GET', payload, raw = false) {
  const headers = { Authorization: 'Bearer ' + sessionToken.value }
  if (payload !== undefined) headers['Content-Type'] = raw ? 'application/zip' : 'application/json'
  const response = await fetch('/api' + path, {
    method, headers,
    body: payload === undefined ? undefined : raw ? payload : JSON.stringify(payload),
  })
  if (!response.ok) {
    const result = await response.json().catch(() => ({}))
    if (response.status === 401) logout()
    throw new Error(result.error || 'HTTP ' + response.status)
  }
  return response
}

async function request(path, method, payload, raw) {
  return (await api(path, method, payload, raw)).json()
}

async function refresh() {
  if (!sessionToken.value) return
  data.value = await request('/status')
  if (!settings.value) settings.value = { ...data.value.state.settings }
}

async function refreshMetrics() {
  if (!sessionToken.value || !['overview', 'operations'].includes(page.value)) return
  metric.value = await request('/metrics')
}

async function logRefresh() {
  if (!logSource.value) return
  const path = logSource.value === 'app' ? '/app/logs' : '/builds/' + logBuildId.value + '/logs'
  const result = await request(path)
  logText.value = result.logs
}

async function action(fn, message = t('已保存', 'Saved')) {
  busy.value = true
  error.value = ''
  feedback.value = ''
  try {
    await fn()
    await refresh()
    feedback.value = message
    window.clearTimeout(feedbackTimer)
    feedbackTimer = window.setTimeout(() => { feedback.value = '' }, 4500)
  } catch (issue) {
    error.value = issue.message
  } finally {
    busy.value = false
  }
}

function logout() {
  sessionStorage.removeItem('ops_token')
  sessionToken.value = ''
  data.value = null
  settings.value = null
  issuedToken.value = ''
  configurations.value = {}
  configs.value = {}
}

async function login() {
  sessionToken.value = loginToken.value.trim()
  await action(async () => {
    await refresh()
    sessionStorage.setItem('ops_token', sessionToken.value)
    loginToken.value = ''
    refreshMetrics().catch(() => {})
  }, '')
}

function go(next) {
  page.value = next
  dialog.value = ''
  selected.value = null
  error.value = ''
  logSource.value = ''
  if (next === 'operations') {
    request('/backups').then(value => { backups.value = value || [] }).catch(issue => { error.value = issue.message })
  }
  refreshMetrics().catch(() => {})
}

async function upload(event) {
  const file = event.target.files[0]
  event.target.value = ''
  if (!file) return
  await action(() => request('/plugins', 'POST', file, true), t('插件已导入', 'Plugin imported'))
}

async function importPlugin() {
  await action(async () => {
    await request('/plugins/import', 'POST', importFields.value)
    dialog.value = ''
    importFields.value = {}
  }, t('插件已导入', 'Plugin imported'))
}

function changePlugin(plugin, update) {
  return action(() => request('/plugins/' + plugin.id, 'PATCH', update))
}

async function settingsFor(plugin) {
  selected.value = plugin
  await action(async () => {
    const result = await request('/plugins/' + plugin.id + '/config')
    configurations.value = result.schema || {}
    configs.value = { ...result.values }
    for (const [key, field] of Object.entries(configurations.value)) {
      if (field.type === 'structured' && key in configs.value) configs.value[key] = JSON.stringify(configs.value[key], null, 2)
    }
    dialog.value = 'config'
  }, '')
}

async function saveConfig() {
  await action(async () => {
    const payload = { ...configs.value }
    for (const [key, field] of Object.entries(configurations.value)) {
      if (field.type === 'number' && payload[key] === '') payload[key] = null
      if (field.type === 'structured' && key in payload) payload[key] = payload[key] ? JSON.parse(payload[key]) : null
    }
    await request('/plugins/' + selected.value.id + '/config', 'PUT', payload)
    dialog.value = ''
  })
}

async function download(path, name) {
  await action(async () => {
    const content = await (await api(path)).blob()
    const url = URL.createObjectURL(content)
    const link = document.createElement('a')
    link.href = url
    link.download = name
    link.click()
    setTimeout(() => URL.revokeObjectURL(url), 3000)
  }, '')
}

async function openLogs(source, buildID = '') {
  logSource.value = source
  logBuildId.value = buildID
  logText.value = ''
  dialog.value = 'logs'
  await action(logRefresh, '')
}

function deploy(build) {
  selected.value = build
  deployAt.value = ''
  dialog.value = 'deploy'
}

async function queueDeploy() {
  await action(async () => {
    const deploy_at = deployAt.value ? new Date(deployAt.value).toISOString() : ''
    await request('/deployments', 'POST', { build_id: selected.value.lock.id, deploy_at })
    dialog.value = ''
    go('deployments')
  }, t('已排入部署队列', 'Deployment queued'))
}

let interval
let metricsInterval
let feedbackTimer
onMounted(() => {
  refresh().catch(issue => { error.value = issue.message })
  refreshMetrics().catch(() => {})
  interval = setInterval(() => refresh().catch(() => {}), 5000)
  metricsInterval = setInterval(() => {
    refreshMetrics().catch(() => {})
    if (dialog.value === 'logs') logRefresh().catch(() => {})
  }, 10000)
})
onUnmounted(() => {
  clearInterval(interval)
  clearInterval(metricsInterval)
  clearTimeout(feedbackTimer)
})
</script>

<template>
  <div v-if="!data" class="login-wrap">
    <form class="login panel" @submit.prevent="login">
      <div class="identity"><span class="logo">S</span><strong>Sub2API Ops</strong></div>
      <h1>{{ t('登录管理中心', 'Sign in to operations') }}</h1>
      <label>{{ t('管理令牌', 'Access token') }}<input v-model="loginToken" type="password" autofocus required autocomplete="off"></label>
      <p v-if="error" class="error">{{ error }}</p>
      <button class="primary" :disabled="busy">{{ t('登录', 'Sign in') }}</button>
    </form>
  </div>
  <div v-else class="shell">
    <aside class="sidebar">
      <div class="identity"><span class="logo">S</span><div><strong>Sub2API</strong><small>OPERATIONS</small></div></div>
      <nav :aria-label="t('主导航', 'Primary navigation')">
        <button v-for="[id, icon, title] in nav" :key="id" :class="{ active: page === id }" @click="go(id)">
          <span class="nav-icon" aria-hidden="true">{{ icon }}</span>{{ title }}
        </button>
      </nav>
      <div class="side-footer">
        <span class="dot" :class="{ green: running }"></span>
        <span>{{ running ? t('网关正常', 'Gateway healthy') : t('等待网关状态', 'Gateway status unavailable') }}</span>
      </div>
    </aside>

    <main>
      <header class="topbar">
        <span class="breadcrumb">Sub2API Ops <span>/</span> {{ nav.find(item => item[0] === page)?.[2] }}</span>
        <div class="tools">
          <select v-model="language" :aria-label="t('语言', 'Language')"><option value="zh">简体中文</option><option value="en">English</option></select>
          <select v-model="theme" :aria-label="t('主题', 'Appearance')">
            <option value="system">{{ t('跟随系统', 'System') }}</option><option value="light">{{ t('浅色', 'Light') }}</option><option value="dark">{{ t('深色', 'Dark') }}</option>
          </select>
          <button @click="logout">{{ t('退出', 'Sign out') }}</button>
        </div>
      </header>

      <div class="content">
        <div v-if="status.hold" class="banner error">
          <strong>{{ t('自动部署已暂停', 'Deployments paused') }}</strong>
          <span>{{ status.hold }}</span>
          <button @click="go('operations')">{{ t('查看恢复操作', 'Recovery controls') }}</button>
        </div>
        <div v-if="error && !dialog" class="banner error" role="alert">{{ error }}</div>
        <div v-if="feedback" class="toast" role="status">{{ feedback }}</div>

        <template v-if="page === 'overview'">
          <div class="section-title">
            <div><h1>{{ t('网关概览', 'Gateway overview') }}</h1><p>{{ t('查看生产版本、服务状态和最近的交付活动。', 'Track the production release, service health, and recent delivery activity.') }}</p></div>
            <button class="primary" @click="go('builds'); dialog = 'build'">{{ t('新建构建', 'New build') }}</button>
          </div>
          <div v-if="!status.adoption" class="banner"><strong>{{ t('尚未接管安装', 'Installation awaiting adoption') }}</strong><button @click="go('deployments'); dialog = 'adopt'">{{ t('检查 Compose 安装', 'Inspect Compose installation') }}</button></div>
          <div class="cards">
            <article class="panel stat"><span>{{ t('网关状态', 'Gateway health') }}</span><strong><i class="dot" :class="{ green: running }"></i>{{ running ? t('正常', 'Healthy') : t('未知', 'Unknown') }}</strong><small>{{ metric?.container?.status || t('等待容器信息', 'Waiting for container data') }}</small></article>
            <article class="panel stat"><span>{{ t('生产版本', 'Production release') }}</span><strong>{{ current }}</strong><small>{{ activeBuild ? short(activeBuild.lock.id) : t('现有安装', 'Existing installation') }}</small></article>
            <article class="panel stat"><span>{{ t('最新官方版本', 'Latest official release') }}</span><strong>{{ latest }}</strong><button class="link" @click="action(() => request('/upstream/check', 'POST', {}), t('正在检查更新', 'Checking for updates'))">{{ t('检查更新', 'Check for updates') }}</button></article>
            <article class="panel stat"><span>{{ t('启用插件', 'Enabled plugins') }}</span><strong>{{ countEnabled }}<em> / {{ plugins.length }}</em></strong><small>{{ status.pending ? t('有待部署的改动', 'Changes pending') : t('配置已同步', 'Configuration in sync') }}</small></article>
          </div>
          <div class="overview-grid">
            <article class="panel table-panel">
              <div class="panel-header"><h2>{{ t('最近构建', 'Recent builds') }}</h2><button class="link" @click="go('builds')">{{ t('所有构建', 'All builds') }} →</button></div>
              <div v-if="!builds.length" class="empty"><strong>{{ t('还没有构建记录', 'No builds yet') }}</strong><span>{{ t('完成 GitHub 集成后即可创建构建。', 'Configure GitHub integration to queue your first build.') }}</span></div>
              <div v-for="build in builds.slice(0, 5)" :key="build.lock.id" class="activity-row">
                <div><strong>{{ build.lock.release.tag || t('最新官方版本', 'Latest official release') }}</strong><small>{{ short(build.lock.id) }}</small></div>
                <span class="pill" :data-status="build.status">{{ label(build.status) }}</span><time>{{ datetime(build.created) }}</time>
              </div>
            </article>
            <article class="panel">
              <div class="panel-header"><h2>{{ t('服务器资源', 'Server resources') }}</h2></div>
              <div class="resource"><span>CPU</span><strong>{{ metric?.stats?.CPUPerc || '—' }}</strong></div>
              <div class="resource"><span>{{ t('内存', 'Memory') }}</span><strong>{{ metric?.stats?.MemUsage || '—' }}</strong></div>
              <div class="resource"><span>{{ t('容器', 'Container') }}</span><strong>{{ short(metric?.container?.id) }}</strong></div>
            </article>
          </div>
        </template>

        <template v-if="page === 'plugins'">
          <div class="section-title">
            <div><h1>{{ t('插件', 'Plugins') }}</h1><p>{{ t('管理下次构建使用的插件与版本。', 'Manage the plugins and versions selected for the next build.') }}</p></div>
            <div class="row"><button @click="dialog = 'import'; importFields = {}">{{ t('从链接导入', 'Import from URL') }}</button><label class="button primary">{{ t('上传 ZIP', 'Upload ZIP') }}<input type="file" accept=".zip,application/zip" class="file" @change="upload"></label></div>
          </div>
          <div v-if="status.pending" class="banner"><strong>{{ t('有待部署的插件改动', 'Plugin changes are pending') }}</strong><button @click="go('builds'); dialog = 'build'">{{ t('创建构建', 'Create build') }}</button></div>
          <div class="panel table-panel">
            <div v-if="!plugins.length" class="empty"><strong>{{ t('没有已安装的插件', 'No installed plugins') }}</strong><span>{{ t('上传一个 ZIP，或从 GitHub 导入。', 'Upload a ZIP or import a GitHub package.') }}</span></div>
            <div v-for="plugin in plugins" :key="plugin.id" class="plugin-row">
              <div><strong>{{ plugin.name }}</strong><small>{{ plugin.id }} · {{ plugin.author }}</small><small>{{ t('生产', 'Production') }} · {{ activeBuild?.report?.included?.includes(plugin.id) ? activeBuild.lock.plugins.find(p => p.id === plugin.id)?.version : t('未部署', 'Absent') }}</small></div>
              <label>{{ t('期望版本', 'Desired version') }}<select :value="plugin.version" @change="changePlugin(plugin, { version: $event.target.value })"><option v-for="item in status.package_history[plugin.id]" :key="item.version">{{ item.version }}</option></select></label>
              <label>{{ t('优先级', 'Priority') }}<input type="number" :value="plugin.priority_override ?? plugin.priority" @change="changePlugin(plugin, { priority: Number($event.target.value) })"></label>
              <label>{{ t('兼容策略', 'Compatibility') }}<select :value="plugin.policy" @change="changePlugin(plugin, { policy: $event.target.value })"><option value="strict">{{ t('严格', 'Strict') }}</option><option value="permissive">{{ t('宽松', 'Permissive') }}</option></select></label>
              <label class="check"><input type="checkbox" :checked="plugin.enabled" @change="changePlugin(plugin, { enabled: $event.target.checked })">{{ t('启用', 'Enabled') }}</label>
              <div class="row">
                <button @click="selected = plugin; dialog = 'manifest'">{{ t('源码改动', 'Source changes') }}</button>
                <button v-if="Object.keys(plugin.config_schema || {}).length" @click="settingsFor(plugin)">{{ t('配置', 'Configure') }}</button>
                <button class="danger-text" @click="selected = plugin; dialog = 'uninstall'">{{ t('卸载', 'Uninstall') }}</button>
              </div>
            </div>
          </div>
        </template>

        <template v-if="page === 'builds'">
          <div class="section-title"><div><h1>{{ t('构建', 'Builds') }}</h1><p>{{ t('跟踪 GitHub Actions、检查插件报告并部署成功镜像。', 'Track Actions runs, review plugin reports, and deploy successful images.') }}</p></div><button class="primary" @click="dialog = 'build'">{{ t('新建构建', 'New build') }}</button></div>
          <div class="panel table-panel">
            <div v-if="!builds.length" class="empty"><strong>{{ t('还没有构建记录', 'No builds yet') }}</strong></div>
            <div v-for="build in builds" :key="build.lock.id" class="list-row">
              <div><strong>{{ build.lock.release.tag || t('最新官方版本', 'Latest stable') }}</strong><small>{{ short(build.lock.id) }} · {{ datetime(build.created) }}</small><small v-if="build.stages?.length">{{ build.stages.map(stage => stage.name + ' · ' + label(stage.conclusion || stage.status)).join(' / ') }}</small><small v-if="build.error" class="danger-text">{{ build.error }}</small></div>
              <span class="pill" :data-status="build.status">{{ label(build.status) }}</span>
              <div class="row">
                <a v-if="build.url" :href="build.url" target="_blank" rel="noopener noreferrer">GitHub ↗</a>
                <button v-if="build.run_id" @click="openLogs('build', build.lock.id)">{{ t('日志', 'Logs') }}</button>
                <button v-if="build.report" @click="selected = build; dialog = 'report'">{{ t('报告', 'Report') }}</button>
                <button v-if="build.status === 'succeeded' && integration.allow_deploy" @click="deploy(build)">{{ t('部署', 'Deploy') }}</button>
              </div>
            </div>
          </div>
        </template>

        <template v-if="page === 'deployments'">
          <div class="section-title"><div><h1>{{ t('部署', 'Deployments') }}</h1><p>{{ t('记录生产镜像切换、备份与回滚。', 'Review production image changes, backups, and rollbacks.') }}</p></div><div class="row">
            <button v-if="!status.adoption" class="primary" @click="dialog = 'adopt'">{{ t('接管安装', 'Adopt installation') }}</button>
            <button v-if="status.adoption && deployments.length" @click="dialog = 'rollback'">{{ t('回滚', 'Roll back') }}</button>
          </div></div>
          <div class="panel table-panel">
            <div v-if="!deployments.length" class="empty"><strong>{{ t('还没有部署记录', 'No deployments yet') }}</strong></div>
            <div v-for="item in deployments" :key="item.id" class="list-row">
              <div><strong>{{ short(item.build_id) !== '—' ? short(item.build_id) : t('初始镜像', 'Baseline image') }}</strong><small>{{ item.id }} · {{ datetime(item.deploy_at || item.started) }}</small><small v-if="item.error" class="danger-text">{{ item.error }}</small></div>
              <span class="pill" :data-status="item.status">{{ label(item.status) }}</span>
              <div class="row"><button @click="selected = item; dialog = 'report'">{{ t('详情', 'Details') }}</button><button v-if="item.status === 'queued'" @click="action(() => request('/deployments/' + item.id, 'DELETE'))">{{ t('取消部署', 'Cancel') }}</button></div>
            </div>
          </div>
        </template>

        <template v-if="page === 'operations'">
          <div class="section-title"><div><h1>{{ t('系统运维', 'Operations') }}</h1><p>{{ t('查看应用日志、备份和管理操作记录。', 'Inspect application logs, database backups, and audit history.') }}</p></div><button @click="openLogs('app')">{{ t('应用日志', 'Application logs') }}</button></div>
          <article v-if="status.hold" class="panel form-panel">
            <h2>{{ t('确认恢复', 'Acknowledge recovery') }}</h2>
            <label>{{ t('已恢复的确切镜像引用', 'Exact recovered image reference') }}<input v-model="recoveryImage"></label>
            <button @click="action(() => request('/recovery', 'POST', { image: recoveryImage }))">{{ t('验证并解锁', 'Verify and unlock') }}</button>
          </article>
          <article class="panel table-panel">
            <div class="panel-header"><h2>{{ t('数据库备份', 'Database backups') }}</h2></div>
            <div v-if="!backups.length" class="empty">{{ t('没有可下载的备份。', 'No downloadable backups.') }}</div>
            <div v-for="item in backups" :key="item.backup" class="list-row"><div><strong>{{ item.backup }}</strong><small>{{ datetime(item.started) }}</small></div><button @click="download('/backups/' + item.backup, item.backup + '.dump')">{{ t('下载备份', 'Download backup') }}</button></div>
          </article>
          <article class="panel table-panel">
            <div class="panel-header"><h2>{{ t('审计日志', 'Audit log') }}</h2></div>
            <div v-if="!status.audit?.length" class="empty">{{ t('暂无审计记录。', 'No audit events.') }}</div>
            <div v-for="item in [...(status.audit || [])].reverse().slice(0, 40)" :key="item.at + item.action" class="list-row"><div><strong>{{ item.action }}</strong><small>{{ item.actor }} · {{ item.target }}</small></div><time>{{ datetime(item.at) }}</time></div>
          </article>
        </template>

        <template v-if="page === 'settings'">
          <div class="section-title"><div><h1>{{ t('设置', 'Settings') }}</h1><p>{{ t('配置更新策略，管理外部工具的访问权限。', 'Set update policies and manage external tool access.') }}</p></div></div>
          <div class="overview-grid settings">
            <form v-if="settings" class="panel form-panel" @submit.prevent="action(() => request('/settings', 'PUT', settings))">
              <h2>{{ t('自动化策略', 'Automation') }}</h2>
              <label>{{ t('官方版本更新', 'Official release updates') }}<select v-model="settings.update_mode"><option value="manual">{{ t('手动', 'Manual') }}</option><option value="semi-automatic">{{ t('自动构建，手动部署', 'Build automatically, deploy manually') }}</option><option value="automatic">{{ t('自动构建与部署', 'Automatic build and deployment') }}</option></select></label>
              <label>{{ t('插件改动应用方式', 'Plugin change strategy') }}<select v-model="settings.strategy"><option value="batch">{{ t('批量', 'Batch') }}</option><option value="immediate">{{ t('立即', 'Immediate') }}</option><option value="scheduled">{{ t('定时', 'Scheduled') }}</option></select></label>
              <label v-if="settings.strategy === 'scheduled'">{{ t('每日构建时间', 'Daily build time') }}<input v-model="settings.schedule" type="time" required></label>
              <label>{{ t('时区', 'Time zone') }}<input v-model="settings.timezone" placeholder="Asia/Taipei" required></label>
              <button class="primary">{{ t('保存策略', 'Save policy') }}</button>
            </form>
            <article class="panel form-panel">
              <h2>{{ t('构建集成', 'Build integration') }}</h2>
              <div class="resource"><span>{{ t('构建仓库', 'Repository') }}</span><strong>{{ integration.build_repo || '—' }}</strong></div>
              <div class="resource"><span>{{ t('工作流分支', 'Workflow branch') }}</span><strong>{{ integration.ref || '—' }}</strong></div>
              <div class="resource"><span>{{ t('镜像', 'Image') }}</span><strong>{{ integration.image || '—' }}</strong></div>
            </article>
          </div>
          <article class="panel form-panel">
            <h2>{{ t('外部访问令牌', 'External access tokens') }}</h2>
            <form class="row" @submit.prevent="action(async () => { issuedToken = (await request('/tokens', 'POST', { name: tokenName })).token; tokenName = '' })">
              <input v-model="tokenName" :aria-label="t('令牌名称', 'Token name')" placeholder="codex-work" required><button>{{ t('创建令牌', 'Create token') }}</button>
            </form>
            <label v-if="issuedToken">{{ t('复制令牌，只显示一次', 'Copy this token. It is shown once.') }}<input :value="issuedToken" readonly @focus="$event.target.select()"></label>
            <div v-for="item in data.tokens" :key="item.id" class="resource"><span>{{ item.name }}</span><button class="danger-text" @click="selected = item; dialog = 'revoke'">{{ t('撤销', 'Revoke') }}</button></div>
          </article>
        </template>
      </div>
    </main>

    <div v-if="dialog" class="overlay" @click.self="dialog = ''" @keydown.esc="dialog = ''">
      <section class="modal panel" role="dialog" aria-modal="true" aria-labelledby="modal-title">
        <button class="close" :aria-label="t('关闭', 'Close')" @click="dialog = ''">×</button>
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <form v-if="dialog === 'build'" class="stack" @submit.prevent="action(async () => { await request('/builds', 'POST', { tag }); dialog = ''; go('builds') }, t('构建已排队', 'Build queued'))">
          <h2 id="modal-title">{{ t('新建构建', 'New build') }}</h2>
          <label>{{ t('官方版本', 'Official release') }}<input v-model="tag" :placeholder="latest === '—' ? 'v0.2.25' : latest"></label>
          <small>{{ t('留空时使用最新官方稳定版。', 'Leave blank to use the latest official stable release.') }}</small>
          <button class="primary" :disabled="busy">{{ t('开始构建', 'Queue build') }}</button>
        </form>
        <form v-else-if="dialog === 'adopt'" class="stack" @submit.prevent="action(async () => { adoptInspection = await request('/adoption', 'POST', { tag: adoptTag, inspect_only: true }) }, t('安装检查已通过', 'Inspection passed'))">
          <h2 id="modal-title">{{ t('检查现有安装', 'Inspect installation') }}</h2>
          <label>{{ t('当前官方版本', 'Current official release') }}<input v-model="adoptTag" placeholder="v0.2.25" required></label>
          <button :disabled="busy">{{ t('检查 Compose', 'Inspect Compose') }}</button>
          <template v-if="adoptInspection"><pre>{{ JSON.stringify(adoptInspection, null, 2) }}</pre><button type="button" class="primary" :disabled="!integration.allow_deploy || busy" @click="action(async () => { await request('/adoption', 'POST', { tag: adoptTag }); dialog = '' }, t('已接管安装', 'Installation adopted'))">{{ t('接管安装', 'Adopt installation') }}</button></template>
        </form>
        <form v-else-if="dialog === 'import'" class="stack" @submit.prevent="importPlugin">
          <h2 id="modal-title">{{ t('导入插件', 'Import plugin') }}</h2>
          <label>{{ t('来源', 'Source') }}<select v-model="importType" @change="importFields = {}"><option value="url">HTTPS ZIP</option><option value="repo">{{ t('GitHub 仓库', 'GitHub repository') }}</option><option value="release">GitHub Release</option></select></label>
          <label v-if="importType === 'url'">ZIP URL<input v-model="importFields.url" type="url" required></label>
          <template v-else>
            <label>{{ t('仓库', 'Repository') }}<input v-model="importFields.repository" placeholder="owner/repository" required></label>
            <label v-if="importType === 'repo'">{{ t('引用', 'Revision') }}<input v-model="importFields.revision" placeholder="main" required></label>
            <template v-else><label>{{ t('Release 标签', 'Release tag') }}<input v-model="importFields.release" required></label><label>{{ t('ZIP 文件名', 'ZIP asset name') }}<input v-model="importFields.asset" required></label></template>
          </template>
          <button class="primary" :disabled="busy">{{ t('导入', 'Import') }}</button>
        </form>
        <form v-else-if="dialog === 'config'" class="stack" @submit.prevent="saveConfig">
          <h2 id="modal-title">{{ selected.name }}</h2>
          <label v-for="(field, key) in configurations" :key="key">{{ field.label || key }}
            <textarea v-if="field.type === 'structured'" v-model="configs[key]" rows="4"></textarea>
            <select v-else-if="field.type === 'select'" v-model="configs[key]"><option v-for="option in field.options" :key="option">{{ option }}</option></select>
            <input v-else-if="field.type === 'switch'" v-model="configs[key]" type="checkbox">
            <input v-else-if="field.type === 'number'" v-model.number="configs[key]" type="number" step="any">
            <input v-else v-model="configs[key]" :type="field.type === 'password' ? 'password' : 'text'" autocomplete="off">
          </label>
          <button class="primary" :disabled="busy">{{ t('保存', 'Save') }}</button>
        </form>
        <div v-else-if="dialog === 'manifest' || dialog === 'report'" class="stack">
          <h2 id="modal-title">{{ dialog === 'report' ? t('详细报告', 'Details') : selected.name }}</h2>
          <pre>{{ JSON.stringify(selected.report || selected, null, 2) }}</pre>
          <button v-if="dialog === 'manifest'" @click="download('/plugins/' + selected.id + '/package', selected.id + '-' + selected.version + '.zip')">{{ t('下载源码修改包', 'Download source modifications') }}</button>
        </div>
        <div v-else-if="dialog === 'logs'" class="stack">
          <h2 id="modal-title">{{ t('日志', 'Logs') }}</h2>
          <pre class="logs">{{ logText || t('还没有可读取的日志。', 'No log output yet.') }}</pre>
          <button @click="action(logRefresh, '')">{{ t('刷新', 'Refresh') }}</button>
        </div>
        <form v-else-if="dialog === 'deploy'" class="stack" @submit.prevent="queueDeploy">
          <h2 id="modal-title">{{ t('部署到生产', 'Deploy to production') }}</h2>
          <p>{{ selected.lock.release.tag }} · {{ short(selected.lock.id) }}</p>
          <label>{{ t('计划时间（留空立即执行）', 'Schedule (blank for now)') }}<input v-model="deployAt" type="datetime-local"></label>
          <button class="primary" :disabled="busy">{{ t('确认部署', 'Queue deployment') }}</button>
        </form>
        <div v-else class="stack">
          <h2 id="modal-title">{{ dialog === 'rollback' ? t('回滚到上一镜像', 'Roll back to previous image') : selected.name }}</h2>
          <button v-if="dialog === 'rollback'" class="primary" :disabled="busy" @click="action(async () => { await request('/deployments/rollback', 'POST', {}); dialog = '' }, t('回滚已排队', 'Rollback queued'))">{{ t('确认回滚', 'Queue rollback') }}</button>
          <button v-else-if="dialog === 'uninstall'" class="primary" :disabled="busy" @click="action(async () => { await request('/plugins/' + selected.id, 'DELETE'); dialog = '' })">{{ t('确认卸载', 'Uninstall plugin') }}</button>
          <button v-else-if="dialog === 'revoke'" class="primary" :disabled="busy" @click="action(async () => { await request('/tokens/' + selected.id, 'DELETE'); dialog = '' })">{{ t('撤销令牌', 'Revoke token') }}</button>
        </div>
      </section>
    </div>
  </div>
</template>
