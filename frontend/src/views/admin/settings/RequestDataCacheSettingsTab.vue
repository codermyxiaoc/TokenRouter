<template>
  <!-- 数据缓存设置：普通请求与错误请求的端点信息缓存分开配置，支持手动清除 -->
  <section class="card" data-testid="request-data-cache-settings">
    <div class="flex flex-wrap items-start justify-between gap-4 border-b border-gray-100 px-6 py-4 dark:border-dark-700">
      <div class="min-w-0">
        <h2 class="text-lg font-semibold text-gray-900 dark:text-white">{{ t('admin.requestDataCacheSettings.title') }}</h2>
        <p class="mt-1 text-sm text-gray-500">{{ t('admin.requestDataCacheSettings.description') }}</p>
      </div>
      <div class="flex shrink-0 gap-2">
        <button type="button" class="btn btn-secondary btn-sm" :disabled="loading || busy" @click="load">
          <Icon name="refresh" size="sm" class="mr-1" />{{ t('common.refresh') }}
        </button>
        <button type="button" class="btn btn-danger btn-sm" :disabled="loading || busy" data-testid="data-cache-clear-all" @click="askClear('all')">
          {{ t('admin.requestDataCacheSettings.clearAll') }}
        </button>
      </div>
    </div>

    <div v-if="loading" class="p-10 text-center text-gray-500" role="status">{{ t('common.loading') }}</div>
    <div v-else-if="form" class="space-y-6 p-6">
      <RequestDataCacheScopeCard
        ref="normalCard"
        v-model="form.normal"
        kind="normal"
        :title="t('admin.requestDataCacheSettings.normalTitle')"
        :hint="t('admin.requestDataCacheSettings.normalHint')"
        :groups="groups"
        :count="stats.normal"
        :disabled="busy"
        @clear="askClear('normal')"
      />
      <RequestDataCacheScopeCard
        ref="errorCard"
        v-model="form.error"
        kind="error"
        :title="t('admin.requestDataCacheSettings.errorTitle')"
        :hint="t('admin.requestDataCacheSettings.errorHint')"
        :groups="groups"
        :count="stats.error"
        :disabled="busy"
        @clear="askClear('error')"
      />
      <!-- 两类请求共用同一份清空计划，采集范围不限制整表清理。 -->
      <div class="rounded-lg border border-gray-200 p-5 dark:border-dark-600" data-testid="data-cache-schedule">
        <div class="flex items-start justify-between gap-4">
          <div class="min-w-0">
            <h3 class="text-base font-semibold text-gray-900 dark:text-white">{{ t('admin.requestDataCacheSettings.scheduledClearAll') }}</h3>
            <p class="mt-1 text-sm text-gray-500 dark:text-dark-400">{{ t(form.scheduled_clear_all ? 'admin.requestDataCacheSettings.scheduledClearHint' : 'admin.requestDataCacheSettings.scheduledClearOff') }}</p>
          </div>
          <Toggle v-model="form.scheduled_clear_all" :disabled="busy" :aria-label="t('admin.requestDataCacheSettings.scheduledClearAll')" />
        </div>
        <div v-if="form.scheduled_clear_all" class="mt-4 space-y-3">
          <div class="grid max-w-2xl gap-3 sm:grid-cols-2">
            <div>
              <label for="data-cache-schedule" class="input-label">{{ t('admin.requestDataCacheSettings.schedule') }}</label>
              <Select
                id="data-cache-schedule"
                v-model="schedulePreset"
                :aria-label="t('admin.requestDataCacheSettings.schedule')"
                :options="scheduleOptions"
                :disabled="busy"
              />
            </div>
            <div v-if="schedulePreset === 'custom'">
              <label for="data-cache-cron" class="input-label">{{ t('admin.requestDataCacheSettings.cronLabel') }}</label>
              <input
                id="data-cache-cron"
                v-model="customSchedule"
                type="text"
                class="input font-mono"
                placeholder="0 3 * * *"
                :disabled="busy"
                :aria-invalid="invalidSchedule"
                aria-describedby="data-cache-cron-hint"
              />
              <p id="data-cache-cron-hint" class="mt-1 text-xs" :class="invalidSchedule ? 'text-red-500' : 'text-gray-500'">
                {{ t('admin.requestDataCacheSettings.cronHint') }}
              </p>
            </div>
          </div>
          <p v-if="schedulePreset === ''" class="text-sm text-gray-500 dark:text-dark-400">
            {{ t('admin.requestDataCacheSettings.opsScheduleHint') }}
          </p>
          <p class="text-sm text-amber-700 dark:text-amber-300" role="alert">
            {{ t('admin.requestDataCacheSettings.scheduledClearWarning') }}
          </p>
        </div>
      </div>
      <div class="flex justify-end">
        <button type="button" class="btn btn-primary" :disabled="busy || invalid" data-testid="data-cache-save" @click="save">
          {{ t('common.save') }}
        </button>
      </div>
    </div>

    <ConfirmDialog
      :show="clearTarget !== null"
      :title="t('admin.requestDataCacheSettings.clearConfirmTitle')"
      :message="clearTarget === 'all' ? t('admin.requestDataCacheSettings.clearAllConfirm') : t('admin.requestDataCacheSettings.clearConfirm', { target: clearTargetLabel })"
      :confirm-text="t('admin.requestDataCacheSettings.clear')"
      :loading="busy"
      danger
      @confirm="confirmClear"
      @cancel="clearTarget = null"
    />
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import Toggle from '@/components/common/Toggle.vue'
import Select from '@/components/common/Select.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import RequestDataCacheScopeCard from './RequestDataCacheScopeCard.vue'
import { requestDataCacheAPI, type RequestDataCacheKind, type RequestDataCacheScope, type RequestDataCacheSettings, type RequestDataCacheStats, type RequestDataCacheView } from '@/api/admin/requestDataCache'
import { groupsAPI } from '@/api/admin/groups'
import { useAppStore } from '@/stores/app'
import { extractApiErrorMessage } from '@/utils/apiError'
import type { AdminGroup } from '@/types'

const { t } = useI18n()
const app = useAppStore()

const loading = ref(true)
const busy = ref(false)
const form = ref<RequestDataCacheSettings | null>(null)
const stats = ref<RequestDataCacheStats>({ normal: 0, error: 0 })
const groups = ref<AdminGroup[]>([])
const clearTarget = ref<RequestDataCacheKind | null>(null)
const normalCard = ref<{ invalid: boolean } | null>(null)
const errorCard = ref<{ invalid: boolean } | null>(null)

const dailySchedule = '0 3 * * *'
const schedulePreset = ref('')
const customSchedule = ref('')
const scheduleOptions = computed(() => [
  { value: '0 * * * *', label: t('admin.requestDataCacheSettings.hourly') },
  { value: '0 */6 * * *', label: t('admin.requestDataCacheSettings.everySixHours') },
  { value: dailySchedule, label: t('admin.requestDataCacheSettings.daily') },
  { value: '0 3 * * 0', label: t('admin.requestDataCacheSettings.weekly') },
  { value: 'custom', label: t('admin.requestDataCacheSettings.custom') },
  { value: '', label: t('admin.requestDataCacheSettings.opsSchedule') }
])
// 空值表示跟随运维，不能把未填写的自定义计划当作该选项提交。具体 Cron 语法由服务端校验。
const invalidSchedule = computed(() => Boolean(form.value?.scheduled_clear_all &&
  schedulePreset.value === 'custom' && customSchedule.value.trim().split(/\s+/).length !== 5))
const invalid = computed(() => Boolean(normalCard.value?.invalid || errorCard.value?.invalid || invalidSchedule.value))
const clearTargetLabel = computed(() => {
  if (clearTarget.value === 'normal') return t('admin.requestDataCacheSettings.targetNormal')
  if (clearTarget.value === 'error') return t('admin.requestDataCacheSettings.targetError')
  return t('admin.requestDataCacheSettings.targetAll')
})

// 只保留采集字段，避免滚动升级时把旧版的分类时长再次提交。
function captureScope(scope: RequestDataCacheScope): RequestDataCacheScope {
  return {
    enabled: scope.enabled,
    all_groups: scope.all_groups,
    group_ids: [...(scope.group_ids ?? [])],
    include_ungrouped: scope.include_ungrouped
  }
}

function applyView(view: RequestDataCacheView) {
  const schedule = view.settings.clear_all_schedule?.trim() ?? ''
  const enabled = view.settings.scheduled_clear_all === true
  form.value = {
    scheduled_clear_all: enabled,
    clear_all_schedule: schedule,
    normal: captureScope(view.settings.normal),
    error: captureScope(view.settings.error)
  }
  // 沿用已开启的运维计划。未设置计划时，首次开启预选每天凌晨三点。
  const selected = !enabled && !schedule ? dailySchedule : schedule
  schedulePreset.value = scheduleOptions.value.some(option => option.value === selected) ? selected : 'custom'
  customSchedule.value = schedulePreset.value === 'custom' ? schedule : ''
  stats.value = view.stats
}

async function load() {
  loading.value = true
  try {
    const [view, allGroups] = await Promise.all([requestDataCacheAPI.get(), groupsAPI.getAllIncludingInactive()])
    applyView(view)
    groups.value = allGroups
  } catch (err) {
    app.showError(extractApiErrorMessage(err, t('admin.requestDataCacheSettings.loadFailed')))
  } finally {
    loading.value = false
  }
}

async function save() {
  if (!form.value || invalid.value) return
  busy.value = true
  try {
    const schedule = schedulePreset.value === 'custom' ? customSchedule.value.trim() : schedulePreset.value
    applyView(await requestDataCacheAPI.update({
      ...form.value,
      clear_all_schedule: form.value.scheduled_clear_all ? schedule : form.value.clear_all_schedule
    }))
    app.showSuccess(t('admin.requestDataCacheSettings.saved'))
  } catch (err) {
    app.showError(extractApiErrorMessage(err, t('admin.requestDataCacheSettings.saveFailed')))
  } finally {
    busy.value = false
  }
}

function askClear(kind: RequestDataCacheKind) {
  clearTarget.value = kind
}

// 清除只刷新统计，不覆盖尚未保存的表单修改。
async function confirmClear() {
  const kind = clearTarget.value
  if (!kind) return
  busy.value = true
  try {
    const result = await requestDataCacheAPI.clear(kind)
    stats.value = result.stats
    // 清除全部为整表 TRUNCATE，条数是统计估算值。
    app.showSuccess(t(kind === 'all' ? 'admin.requestDataCacheSettings.clearedAll' : 'admin.requestDataCacheSettings.cleared', { count: result.deleted }))
    clearTarget.value = null
  } catch (err) {
    app.showError(extractApiErrorMessage(err, t('admin.requestDataCacheSettings.clearFailed')))
  } finally {
    busy.value = false
  }
}

onMounted(load)
</script>
