<template>
  <div class="border-t border-gray-200 pt-4 dark:border-dark-600" data-testid="image-input-models">
    <label class="input-label">{{ t('admin.accounts.imageInputModels') }}</label>
    <p class="mb-2 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.imageInputModelsHint') }}</p>
    <ModelTagInput
      :models="modelValue"
      :platform="platform"
      :placeholder="t('admin.accounts.imageInputModelsPlaceholder')"
      @update:models="emit('update:modelValue', normalizeImageInputModels($event))"
    />
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import ModelTagInput from '@/components/admin/channel/ModelTagInput.vue'
import { normalizeImageInputModels } from './imageInputModels'

// 复用现有标签输入器，避免把对外白名单中的别名误作上游能力声明。
defineProps<{ modelValue: string[]; platform: string }>()
const emit = defineEmits<{ 'update:modelValue': [models: string[]] }>()
const { t } = useI18n()
</script>
