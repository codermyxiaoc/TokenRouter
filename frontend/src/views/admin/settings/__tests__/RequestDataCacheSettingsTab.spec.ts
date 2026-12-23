import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import RequestDataCacheSettingsTab from '../RequestDataCacheSettingsTab.vue'
import Select from '@/components/common/Select.vue'

const api = vi.hoisted(() => ({ get: vi.fn(), update: vi.fn(), clear: vi.fn() }))
const groups = vi.hoisted(() => ({ getAllIncludingInactive: vi.fn() }))
const { showSuccess, showError } = vi.hoisted(() => ({ showSuccess: vi.fn(), showError: vi.fn() }))
vi.mock('@/api/admin/requestDataCache', () => ({ requestDataCacheAPI: api }))
vi.mock('@/api/admin/groups', () => ({ groupsAPI: groups }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess, showError }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key }),
}))

const scope = (extra: Record<string, unknown> = {}) => ({
  enabled: false, all_groups: true, group_ids: [], include_ungrouped: true, ...extra,
})
const view = (normal = scope(), error = scope({ enabled: true })) => ({
  settings: { normal, error }, stats: { normal: 3, error: 5 },
})

// Toggle 用按钮替身，便于直接切换；确认框只在打开时渲染确认按钮。
const stubs = {
  Icon: true, Select: true,
  GroupSelector: { props: ['disabled'], template: '<div data-testid="group-selector" :data-disabled="String(disabled)" />' },
  Toggle: { props: ['modelValue'], emits: ['update:modelValue'], template: '<button class="toggle" @click="$emit(\'update:modelValue\', !modelValue)" />' },
  ConfirmDialog: { props: ['show'], emits: ['confirm', 'cancel'], template: '<div v-if="show"><button data-testid="confirm-ok" @click="$emit(\'confirm\')">ok</button></div>' },
}

async function render() {
  const wrapper = mount(RequestDataCacheSettingsTab, { global: { stubs } })
  await flushPromises()
  return wrapper
}

describe('数据缓存设置', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.get.mockResolvedValue(view())
    groups.getAllIncludingInactive.mockResolvedValue([])
  })

  it('普通请求与错误请求分开展示条数，开启普通请求只改普通配置', async () => {
    api.update.mockImplementation(async (s) => ({ settings: s, stats: { normal: 3, error: 5 } }))
    const wrapper = await render()
    expect(wrapper.get('[data-testid="data-cache-normal-count"]').text()).toContain('admin.requestDataCacheSettings.cachedCount')
    await wrapper.get('[data-testid="data-cache-normal"] .toggle').trigger('click')
    expect(wrapper.find('[data-testid="data-cache-normal-ttl"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="data-cache-error-ttl"]').exists()).toBe(false)
    await wrapper.get('[data-testid="data-cache-save"]').trigger('click')
    await flushPromises()
    expect(api.update).toHaveBeenCalledWith({
      scheduled_clear_all: false,
      clear_all_schedule: '',
      normal: scope({ enabled: true }),
      error: scope({ enabled: true }),
    })
    expect(showSuccess).toHaveBeenCalled()
  })

  it('按分组缓存但未选择分组且不含未分组请求时禁止保存', async () => {
    api.get.mockResolvedValue(view(scope({ enabled: true, all_groups: false, include_ungrouped: false })))
    const wrapper = await render()
    expect(wrapper.text()).toContain('admin.requestDataCacheSettings.groupsRequired')
    expect(wrapper.get('[data-testid="data-cache-save"]').attributes('disabled')).toBeDefined()
  })

  it('保存请求进行中锁定分组勾选，避免回包覆盖保存期间的勾选', async () => {
    api.get.mockResolvedValue(view(scope({ enabled: true, all_groups: false, group_ids: [1] })))
    let resolveUpdate: (v: unknown) => void = () => {}
    api.update.mockImplementation(() => new Promise((r) => { resolveUpdate = r }))
    const wrapper = await render()
    const selector = () => wrapper.get('[data-testid="data-cache-normal"] [data-testid="group-selector"]')
    expect(selector().attributes('data-disabled')).toBe('false')
    await wrapper.get('[data-testid="data-cache-save"]').trigger('click')
    expect(selector().attributes('data-disabled')).toBe('true')
    resolveUpdate(view(scope({ enabled: true, all_groups: false, group_ids: [1] })))
    await flushPromises()
    expect(selector().attributes('data-disabled')).toBe('false')
  })

  it('旧设置默认不全清，开关保存只改变计划并可再次关闭', async () => {
    api.update.mockImplementation(async (settings) => ({ ...view(), settings }))
    const wrapper = await render()
    const toggle = () => wrapper.get('[data-testid="data-cache-schedule"] .toggle')
    const save = () => wrapper.get('[data-testid="data-cache-save"]').trigger('click')
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('scheduledClearOff')
    await toggle().trigger('click')
    expect(wrapper.get('[role="alert"]').text()).toContain('scheduledClearWarning')
    await save()
    await flushPromises()
    expect(api.update).toHaveBeenLastCalledWith({ ...view().settings, scheduled_clear_all: true, clear_all_schedule: '0 3 * * *' })
    expect(wrapper.find('[role="alert"]').exists()).toBe(true)
    await toggle().trigger('click')
    await save()
    await flushPromises()
    expect(api.update).toHaveBeenLastCalledWith({ ...view().settings, scheduled_clear_all: false, clear_all_schedule: '0 3 * * *' })
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(api.clear).not.toHaveBeenCalled()
  })

  it('旧版已开启全清时沿用运维计划，保存不再提交两类旧时长', async () => {
    api.get.mockResolvedValue({
      ...view(),
      settings: {
        scheduled_clear_all: true,
        normal: scope({ ttl_minutes: 1440 }),
        error: scope({ enabled: true, ttl_minutes: 10080 }),
      },
    })
    api.update.mockImplementation(async (settings) => ({ ...view(), settings }))
    const wrapper = await render()
    expect(wrapper.text()).toContain('opsScheduleHint')
    await wrapper.get('[data-testid="data-cache-save"]').trigger('click')
    await flushPromises()
    expect(api.update).toHaveBeenCalledWith({ ...view().settings, scheduled_clear_all: true, clear_all_schedule: '' })
    expect(api.clear).not.toHaveBeenCalled()
  })

  it('切换独立预设、自定义五段 Cron 和沿用运维计划', async () => {
    api.update.mockImplementation(async (settings) => ({ ...view(), settings }))
    const wrapper = await render()
    await wrapper.get('[data-testid="data-cache-schedule"] .toggle').trigger('click')
    const select = () => wrapper.get('[data-testid="data-cache-schedule"]').getComponent(Select)
    const save = () => wrapper.get('[data-testid="data-cache-save"]')
    expect(select().props('modelValue')).toBe('0 3 * * *')
    select().vm.$emit('update:modelValue', '0 * * * *')
    await save().trigger('click')
    await flushPromises()
    expect(api.update).toHaveBeenLastCalledWith({ ...view().settings, scheduled_clear_all: true, clear_all_schedule: '0 * * * *' })
    select().vm.$emit('update:modelValue', 'custom')
    await flushPromises()
    expect(save().attributes('disabled')).toBeDefined()
    await wrapper.get('#data-cache-cron').setValue('20 1 * *')
    expect(save().attributes('disabled')).toBeDefined()
    await wrapper.get('#data-cache-cron').setValue('  20 1 * * 2  ')
    expect(save().attributes('disabled')).toBeUndefined()
    await save().trigger('click')
    await flushPromises()
    expect(api.update).toHaveBeenLastCalledWith({ ...view().settings, scheduled_clear_all: true, clear_all_schedule: '20 1 * * 2' })
    expect(wrapper.get<HTMLInputElement>('#data-cache-cron').element.value).toBe('20 1 * * 2')
    select().vm.$emit('update:modelValue', '')
    await save().trigger('click')
    await flushPromises()
    expect(api.update).toHaveBeenLastCalledWith({ ...view().settings, scheduled_clear_all: true, clear_all_schedule: '' })
    expect(api.clear).not.toHaveBeenCalled()
  })

  it('手动全清独立于定时开关，保留未保存的变更', async () => {
    api.clear.mockResolvedValue({ ...view(), stats: { normal: 0, error: 0 }, deleted: 8 })
    const wrapper = await render()
    await wrapper.get('[data-testid="data-cache-schedule"] .toggle').trigger('click')
    await wrapper.get('[data-testid="data-cache-clear-all"]').trigger('click')
    await wrapper.get('[data-testid="confirm-ok"]').trigger('click')
    await flushPromises()
    expect(api.clear).toHaveBeenCalledWith('all')
    expect(api.update).not.toHaveBeenCalled()
    expect(wrapper.find('[role="alert"]').exists()).toBe(true)
  })

  it('手动清除错误请求缓存只清除错误类别并刷新条数', async () => {
    api.clear.mockResolvedValue({ ...view(), stats: { normal: 3, error: 0 }, deleted: 5 })
    const wrapper = await render()
    await wrapper.get('[data-testid="data-cache-error-clear"]').trigger('click')
    await wrapper.get('[data-testid="confirm-ok"]').trigger('click')
    await flushPromises()
    expect(api.clear).toHaveBeenCalledWith('error')
    expect(api.update).not.toHaveBeenCalled()
    expect(showSuccess).toHaveBeenCalled()
  })
})
