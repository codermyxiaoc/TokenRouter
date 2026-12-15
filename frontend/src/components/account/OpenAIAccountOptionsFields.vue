<template>
  <div class="space-y-4 border-t border-gray-200 pt-4 dark:border-dark-600">
    <UpstreamBillingToggle
      :id="prefix + '-codex-latest-instructions'"
      v-model="options.latestInstructions"
      :label="t('admin.accounts.openai.latestInstructions')"
      :hint="t('admin.accounts.openai.latestInstructionsHint')"
    />
    <template v-if="oauth">
      <UpstreamBillingToggle
        :id="prefix + '-auto-reset-credit'"
        v-model="options.autoReset"
        :label="t('admin.accounts.openai.autoResetCredit')"
        :hint="t('admin.accounts.openai.autoResetCreditHint')"
      />
      <div v-if="options.autoReset" class="space-y-3">
        <div class="grid gap-3 sm:grid-cols-2">
          <div v-for="key in windows" :key="key" class="rounded-lg bg-gray-50 p-3 dark:bg-dark-700">
            <label class="mb-2 flex items-center gap-2 text-sm">
              <input v-model="options.windows[key].selected" type="checkbox" :data-testid="prefix + '-auto-reset-' + key" class="rounded text-primary-600" />
              {{ t('admin.accounts.openai.resetTrigger', { window: key }) }}
            </label>
            <label class="input-label">
              {{ t('admin.accounts.openai.resetThreshold') }}
              <input v-model.number="options.windows[key].percent" type="number" min="0.1" max="100" step="0.1"
                :disabled="!options.windows[key].selected" :data-testid="prefix + '-auto-reset-threshold-' + key" class="input mt-1" />
            </label>
          </div>
        </div>
        <p v-if="!validAutoReset(options)" role="alert" class="text-xs text-red-600">{{ t('admin.accounts.openai.resetInvalid') }}</p>
        <p class="text-xs text-amber-700 dark:text-amber-300">{{ t('admin.accounts.openai.resetWarning') }}</p>
        <p v-if="status" class="input-hint">{{ t('admin.accounts.openai.resetStatus') }} {{ t('admin.accounts.openai.resetStates.' + status) }}</p>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import UpstreamBillingToggle from './UpstreamBillingToggle.vue'
import { validAutoReset, type OpenAIAccountOptions } from './openAIAccountOptions'

const props = defineProps<{ prefix: string; oauth: boolean; state?: unknown }>()
const options = defineModel<OpenAIAccountOptions>({ required: true })
const { t } = useI18n()
const windows = ['5h', '7d'] as const
// 仅展示固定状态，避免渲染上游报错原文和内部兑换标识。
const status = computed(() => {
  const value = (props.state as { status?: unknown } | undefined)?.status
  return typeof value === 'string' && ['checking', 'available', 'resetting', 'success', 'no_credit', 'failed'].includes(value) ? value : ''
})
</script>
