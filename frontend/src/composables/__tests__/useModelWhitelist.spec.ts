import { describe, expect, it, vi } from 'vitest'

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn()
}))

import {
  allModels,
  buildCombinedModelMappingObject,
  findModelWhitelistMappingConflict,
  buildModelMappingObject,
  buildPersistedModelRestriction,
  qoderModelKeyByPublicAlias,
  getPresetMappingsByPlatform,
  getModelsByPlatform,
  splitQoderPersistedModelRestriction,
  splitModelMappingObject
} from '../useModelWhitelist'

describe('useModelWhitelist', () => {
  it.each([
    ['claude-opus-5-6', 'Opus 5.6'],
    ['claude-sonnet-5-6', 'Sonnet 5.6']
  ])('原生 Anthropic 和 Bedrock 预设支持 %s，默认不强制 Global', (model, label) => {
    const models = getModelsByPlatform('anthropic')
    expect(buildModelMappingObject('whitelist', models, [])?.[model]).toBe(model)
    expect(getPresetMappingsByPlatform('anthropic')).toContainEqual(
      expect.objectContaining({ label, from: model, to: model })
    )
    expect(getPresetMappingsByPlatform('bedrock')).toContainEqual(
      expect.objectContaining({ label, from: model, to: 'anthropic.' + model })
    )
  })

  it('智谱、Kimi 与 MiniMax 保留公开型号对应的拼写和高速档', () => {
    expect(getModelsByPlatform('zhipu')).toEqual(expect.arrayContaining([
      'glm-4.5v', 'glm-4.6v', 'glm-4.6v-flash', 'glm-4.6v-flashx', 'glm-5.3-flashx', 'glm-5.3-flashx-legal', 'glm-5.4'
    ]))
    for (const platform of ['kimi', 'moonshot']) {
      expect(getModelsByPlatform(platform)).toEqual(expect.arrayContaining([
        'kimi-k3.1-pro', 'kimi-k3.1-pro-highspeed', 'kimi-k3', 'k3.1-pro', 'k3.1-pro-highspeed',
        'kimi-k2.7-code', 'kimi-k2.7-code-highspeed', 'kimi-k2.6', 'kimi-for-coding-highspeed'
      ]))
    }
    expect(getModelsByPlatform('minimax')).toEqual(expect.arrayContaining(['MiniMax-M4', 'MiniMax-M4-Highspeed']))
  })

  it('Video has no text model or mapping defaults', () => {
    expect(getModelsByPlatform('video')).toEqual([])
    expect(getPresetMappingsByPlatform('video')).toEqual([])
  })

  it('OpenCode 内置目录与现有平台隔离，并仅列出已登记图片型号', () => {
    const models = getModelsByPlatform('opencode_go')
    expect(models).toContain('gpt-5.6-luna')
    expect(models).toContain('jev-1.13')
    expect(models).toContain('jev-1.13-free')
    expect(models).toContain('minimax-m3')
    expect(models).not.toContain('MiniMax-M2.7')
    expect(getModelsByPlatform('openai')).not.toContain('gpt-image-2.5-unknown')
  })

  it('openai 模型列表使用当前默认白名单', () => {
    const models = getModelsByPlatform('openai')

		expect(models).toEqual([
    'gpt-image-2.5-flare',
    'gpt-image-2.5-sunburst',
    'gpt-image-2.6-flare',
    'gpt-image-2.6-sunburst',
			'gpt-5.2',
			'gpt-5.3',
			'gpt-5.3-spark',
			'codex-auto-review',
			'gpt-5.6-sol',
			'gpt-5.6-terra',
			'gpt-5.6-luna',
			'gpt-6-astra',
      'gpt-6-sol',
      'gpt-6.3-astra',
      'gpt-6.2-sol',
      'gpt-6.2-astra',
      'gpt-6.1-sol',
      'gpt-6.1-terra',
      'gpt-6-luna',
			'gpt-5.4',
			'gpt-5.4-mini',
			'gpt-5.5'
		])
  })

  it('openai 预设映射包含 GPT-6 Astra', () => {
    // 裸 GPT-5.6 不再作为快捷映射项，只提供具体产品。
    expect(getPresetMappingsByPlatform('openai').some((mapping) => mapping.from === 'gpt-5.6' || mapping.to === 'gpt-5.6')).toBe(false)
    expect(getPresetMappingsByPlatform('openai')).toEqual(expect.arrayContaining([
      expect.objectContaining({
        label: 'GPT-6 Astra',
        from: 'gpt-6-astra',
        to: 'gpt-6-astra'
      })
    ]))
  })

  it('openai 模型列表不再暴露旧快照、Codex、音频和图片模型', () => {
    const models = getModelsByPlatform('openai')

    expect(models).not.toContain('gpt-5')
    expect(models).not.toContain('gpt-5.1')
    expect(models).not.toContain('gpt-5.1-codex')
    expect(models).not.toContain('gpt-5.1-codex-max')
    expect(models).not.toContain('gpt-5.1-codex-mini')
    expect(models).not.toContain('gpt-5.2-codex')
    expect(models).not.toContain('gpt-5.3-codex')
    expect(models).not.toContain('gpt-5.3-codex-spark')
    expect(models).not.toContain('gpt-5.4-2026-03-05')
    expect(models).not.toContain('gpt-4o-audio-preview')
    expect(models).not.toContain('gpt-image-1')
  })

  it('新增官方型号可选择和原名映射，且不扩展第三方平台预设', () => {
    for (const model of ['gpt-6-sol', 'gpt-6-luna', 'gpt-6.1-sol', 'gpt-6.1-terra', 'gpt-6.2-sol', 'gpt-6.2-astra']) {
      expect(getModelsByPlatform('openai')).toContain(model)
      expect(getPresetMappingsByPlatform('openai')).toEqual(expect.arrayContaining([
        expect.objectContaining({ from: model, to: model })
      ]))
      expect(getModelsByPlatform('opencode_go')).not.toContain(model)
    }
    expect(getModelsByPlatform('anthropic')).toContain('claude-opus-5-5')
    expect(getModelsByPlatform('anthropic')).toContain('claude-sonnet-5-5')
    expect(getModelsByPlatform('antigravity')).toContain('claude-sonnet-5-5-high')
    expect(getPresetMappingsByPlatform('anthropic')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'Opus 5.5', from: 'claude-opus-5-5', to: 'claude-opus-5-5' })
    ]))
    for (const platform of ['opencode_go', 'qoder']) {
      expect(getModelsByPlatform(platform)).not.toContain('claude-opus-5-5')
    }
    expect(getPresetMappingsByPlatform('bedrock').some(mapping => mapping.from === 'claude-opus-5-5')).toBe(false)
  })

  it('Antigravity 新能力包含精确档位且保留旧图片目录', () => {
    // 默认候选和映射不等同于账号授权，仍由后端白名单检查。
    const models = getModelsByPlatform('antigravity')
    for (const family of ['gemini-4-argon', 'claude-opus-5-5', 'claude-sonnet-5-5']) {
      for (const tier of ['low', 'medium', 'high']) expect(models).toContain(`${family}-${tier}`)
    }
    expect(new Set(models).size).toBe(models.length)
    expect(getModelsByPlatform('gemini')).toContain('gemini-4-argon')
    expect(getPresetMappingsByPlatform('antigravity')).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'gemini-4-argon', to: 'gemini-4-argon-high' })
    ]))
  })

  it('antigravity 模型列表包含图片模型兼容项', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toContain('gemini-2.5-flash-image')
    expect(models).toContain('gemini-3.1-flash-image')
    expect(models).toContain('gemini-3-pro-image')
  })

  it('qoder 模型列表提供创建账号快捷候选且不暴露旧 route key', () => {
    const models = getModelsByPlatform('qoder')

    expect(models).toEqual([
      'claude-opus-4-6',
      'auto',
      'performance',
      'efficient',
      'lite',
      'qwen3.8-max',
      'qwen3.7-max',
      'qwen3.7-plus',
      // 新旧 Kimi 模型应同时作为创建账号的快捷候选。
      'kimi-k3',
      'kimi-k2.7-code',
      'glm-5.3',
      'glm-5.2',
      'deepseek-v4-pro',
      'deepseek-v4-flash',
      'minimax-m3',
      'qwen3.6-flash',
      'minimax-m2.7'
    ])
    expect(models).not.toContain('ultimate')
    expect(models).not.toContain('qmodel_latest')
    expect(models).not.toContain('mmodel')
    expect(models).not.toContain('quest-ultimate')
    expect(models).not.toContain('qwen3.5-plus')
    expect(models).not.toContain('qwen3.8-max-preview')
    expect(models).not.toContain('glm-5')
    expect(models).not.toContain('glm-5.1')
  })

  it('qoder 默认账号未触碰模型限制时不会生成限制配置', () => {
    expect(buildPersistedModelRestriction([], [])).toEqual({
      modelMapping: null,
      modelWhitelist: []
    })
  })

  it('qoder 预设映射跟随当前 Qoder CLI 可见模型', () => {
    const presets = getPresetMappingsByPlatform('qoder')

    expect(presets.map(preset => [preset.from, preset.to])).toEqual([
      ['claude-opus-4-6', 'ultimate'],
      ['auto', 'auto'],
      ['performance', 'performance'],
      ['efficient', 'efficient'],
      ['lite', 'lite'],
      ['qwen3.8-max', 'qmodel_38max'],
      ['qwen3.7-max', 'qmodel_latest'],
      ['qwen3.7-plus', 'qmodel'],
      // Kimi-K3 使用新增的独立 latest 路由。
      ['kimi-k3', 'kmodel_latest'],
      ['kimi-k2.7-code', 'kmodel'],
      ['glm-5.3', 'gmodel'],
      ['glm-5.2', 'gm51model'],
      ['deepseek-v4-pro', 'dmodel'],
      ['deepseek-v4-flash', 'dfmodel'],
      ['minimax-m3', 'mmodel'],
      ['qwen3.6-flash', 'q36fmodel'],
      ['minimax-m2.7', 'mmodel']
    ])
    expect(presets.map(preset => preset.from)).not.toContain('qwen3.5-plus')
    expect(presets.map(preset => preset.from)).not.toContain('qwen3.8-max-preview')
    expect(presets.map(preset => preset.from)).not.toContain('glm-5')
  })

  it('qoder 站点模型与预设分别匹配国际站和国内站', () => {
    expect(getModelsByPlatform('qoder', 'global')).toEqual([
      'claude-opus-4-6',
      'auto',
      'performance',
      'efficient',
      'lite',
      'qwen3.8-max',
      'qwen3.7-max',
      'qwen3.7-plus',
      'kimi-k3',
      'kimi-k2.7-code',
      'glm-5.3',
      'glm-5.2',
      'deepseek-v4-pro',
      'deepseek-v4-flash',
      'minimax-m3'
    ])
    expect(getModelsByPlatform('qoder', 'cn')).toEqual([
      'auto',
      'qwen3.8-max',
      'qwen3.7-max',
      'qwen3.7-plus',
      'qwen3.6-flash',
      'deepseek-v4-pro',
      'deepseek-v4-flash',
      'glm-5.3',
      'glm-5.2',
      'kimi-k2.7-code',
      'minimax-m2.7'
    ])
    expect(qoderModelKeyByPublicAlias('minimax-m2.7', 'cn')).toBe('mmodel')
    expect(qoderModelKeyByPublicAlias('minimax-m2.7', 'global')).toBeUndefined()
    expect(qoderModelKeyByPublicAlias('qwen3.8-max', 'global')).toBe('qmodel_38max')
    expect(qoderModelKeyByPublicAlias('qwen3.8-max', 'cn')).toBe('qmodel_38max')
    expect(qoderModelKeyByPublicAlias('qwen3.8-max-preview')).toBeUndefined()
  })

  it('qoder 公开别名到上游 route key 仅用于创建账号快捷填充', () => {
    expect(qoderModelKeyByPublicAlias('claude-opus-4-6')).toBe('ultimate')
    expect(qoderModelKeyByPublicAlias('glm-5.3')).toBe('gmodel')
    expect(qoderModelKeyByPublicAlias('glm-5.2')).toBe('gm51model')
    expect(qoderModelKeyByPublicAlias('kimi-k3')).toBe('kmodel_latest')
    expect(qoderModelKeyByPublicAlias('minimax-m3')).toBe('mmodel')
    expect(qoderModelKeyByPublicAlias('qwen3.5-plus')).toBeUndefined()
    expect(qoderModelKeyByPublicAlias('custom-model')).toBeUndefined()
  })

  it('qoder legacy 映射会保留为显式映射规则', () => {
    expect(splitQoderPersistedModelRestriction({
      'claude-opus-4-6': 'ultimate',
      auto: 'auto',
      custom: 'ultimate'
    })).toEqual({
      allowedModels: [],
      modelMappings: [
        { from: 'claude-opus-4-6', to: 'ultimate' },
        { from: 'auto', to: 'auto' },
        { from: 'custom', to: 'ultimate' }
      ]
    })
  })

  it('qoder 新格式优先使用 model_whitelist，并保留 legacy raw self mapping', () => {
    expect(splitQoderPersistedModelRestriction({
      ultimate: 'ultimate',
      'claude-opus-4-6': 'ultimate'
    }, ['ultimate'])).toEqual({
      allowedModels: ['ultimate'],
      modelMappings: [
        { from: 'ultimate', to: 'ultimate' },
        { from: 'claude-opus-4-6', to: 'ultimate' }
      ]
    })
  })

  it('Claude 模型列表包含新发布的 Claude 模型', () => {
    expect(getModelsByPlatform('claude')).toContain('claude-fable-5-1')
    expect(getModelsByPlatform('antigravity')).toContain('claude-fable-5-1')
    expect(getModelsByPlatform('claude')).toContain('claude-fable-5')
    expect(getModelsByPlatform('antigravity')).toContain('claude-fable-5')
    expect(getModelsByPlatform('claude')).toContain('claude-opus-4-8')
    expect(getModelsByPlatform('claude')).toContain('claude-opus-5')
    expect(getModelsByPlatform('antigravity')).toContain('claude-opus-4-8')
  })

  it.each([
    ['claude-fable-5-2', 'Fable 5.2'],
    ['claude-mythos-5-2', 'Mythos 5.2']
  ])('preserves %s in Anthropic whitelists and presets without inventing provider mappings', (model, label) => {
    for (const platform of ['claude', 'anthropic']) {
      const models = getModelsByPlatform(platform)
      expect(models).toContain(model)
      expect(buildModelMappingObject('whitelist', models, [])?.[model]).toBe(model)
      expect(getPresetMappingsByPlatform(platform)).toEqual(expect.arrayContaining([
        expect.objectContaining({ label, from: model, to: model })
      ]))
    }
    // AWS 未发布 5.2 区域卡前不提供 Bedrock 预设。
    expect(getPresetMappingsByPlatform('bedrock').some(mapping => mapping.from === model)).toBe(false)
    expect(getModelsByPlatform('antigravity')).not.toContain(model)
    expect(getPresetMappingsByPlatform('antigravity').some(mapping => mapping.from === model)).toBe(false)
  })

  it('Bedrock 预设使用官方模型 ID 并保留旧型号合法的版本后缀', () => {
    const presets = getPresetMappingsByPlatform('bedrock')
    const expected = {
      'claude-opus-5': 'us.anthropic.claude-opus-5',
      'claude-opus-4-8': 'us.anthropic.claude-opus-4-8',
      'claude-opus-4-7': 'us.anthropic.claude-opus-4-7',
      'claude-sonnet-5': 'us.anthropic.claude-sonnet-5',
      'claude-opus-4-6': 'us.anthropic.claude-opus-4-6-v1',
      'claude-opus-4-5-thinking': 'us.anthropic.claude-opus-4-5-20251101-v1:0'
    }

    // 预设会直接写入账号配置，逐项核对实际保存的目标 ID。
    for (const [from, to] of Object.entries(expected)) {
      expect(presets.find(preset => preset.from === from)?.to).toBe(to)
    }
  })

  it('xAI 模型列表包含 Grok 4.5 官方模型和别名', () => {
    const models = getModelsByPlatform('grok')

    expect(models).toContain('grok-4.6')
    expect(models).toContain('grok-4.6-latest')
    expect(models).toContain('grok-4.5')
    expect(models).toContain('grok-4.5-latest')
    expect(models).toContain('grok-build-latest')
    expect(models).toContain('grok-imagine-edit')
    expect(models).toContain('grok-imagine-image-2.0')
    expect(models).toContain('grok-imagine-video-1.5')
  })

  it('combined 模式支持 Grok 4.5 官方别名映射', () => {
    const mapping = buildCombinedModelMappingObject(
      ['grok-4.5'],
      [
        { from: 'grok-latest', to: 'grok-4.5' },
        { from: 'grok-4.5-latest', to: 'grok-4.5' },
        { from: 'grok-build-latest', to: 'grok-4.5' }
      ]
    )

    expect(mapping).toEqual({
      'grok-4.5': 'grok-4.5',
      'grok-latest': 'grok-4.5',
      'grok-4.5-latest': 'grok-4.5',
      'grok-build-latest': 'grok-4.5'
    })
  })

  it('grok 模型列表包含 Composer 默认项和兼容别名', () => {
    const models = getModelsByPlatform('grok')

    expect(models).toContain('grok-composer-2.5-fast')
    expect(models).not.toContain('grok-composer')
    expect(models).toContain('composer-2.5')
  })

  it('gemini 模型列表包含原生生图模型且不再列出已停用的 2.x', () => {
    const models = getModelsByPlatform('gemini')

    expect(models).toContain('gemini-3.1-flash-image')
    expect(models).toContain('gemini-3.1-flash-lite-image')
    expect(models).toContain('gemini-3-pro-image')
    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-3.5-flash'))
    expect(models.some(model => model.startsWith('gemini-2.'))).toBe(false)
    // 没有官方价的新型号暂不列入，避免按同族价格误计费。
    for (const unpriced of ['gemini-3.5-flash-lite', 'gemini-3.7-flash', 'gemini-3.8-flash']) {
      expect(models).not.toContain(unpriced)
    }
  })

  it('总表包含 Antigravity 专属型号且不重复', () => {
    const values = allModels.map(model => model.value)
    expect(values).toContain('gemini-2.5-flash-image')
    expect(values).toContain('gemini-4-argon-high')
    expect(new Set(values).size).toBe(values.length)
  })

  it('antigravity 模型列表会把新的 Gemini 图片模型排在前面', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash'))
    expect(models.indexOf('gemini-2.5-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash-lite'))
  })

  it('antigravity 模型列表包含 Gemini 3.1 Pro 通用别名', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toContain('gemini-3.1-pro')
  })

  it('Gemini 4 Carbon exposes the official API model without invented aliases', () => {
    const models = getModelsByPlatform('gemini')
    expect(models).toContain('gemini-4-carbon')
    expect(models).not.toContain('gemini-4-carbon-preview')
    expect(getModelsByPlatform('antigravity')).toContain('gemini-4-carbon')
    expect(getPresetMappingsByPlatform('antigravity')).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'gemini-4-carbon', to: 'gemini-4-carbon' })
    ]))
    expect(buildModelMappingObject('whitelist', ['gemini-4-carbon'], [])).toEqual({
      'gemini-4-carbon': 'gemini-4-carbon'
    })
  })

  it('antigravity 模型列表包含 Gemini 3.6 Flash 分档模型', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toEqual(expect.arrayContaining([
      'gemini-3.6-flash',
      'gemini-3.6-flash-high',
      'gemini-3.6-flash-low',
      'gemini-3.6-flash-medium',
      'gemini-3.6-flash-tiered'
    ]))
  })

  it('whitelist 模式会忽略通配符条目', () => {
    const mapping = buildModelMappingObject('whitelist', ['claude-*', 'gemini-3.1-flash-image'], [])
    expect(mapping).toEqual({
      'gemini-3.1-flash-image': 'gemini-3.1-flash-image'
    })
  })

  it('whitelist 模式会保留 GPT-5.3 Spark 的精确映射', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.3-spark'], [])

    expect(mapping).toEqual({
      'gpt-5.3-spark': 'gpt-5.3-spark'
    })
  })

  it('whitelist keeps GPT-5.4 mini exact mappings', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.4-mini'], [])

    expect(mapping).toEqual({
      'gpt-5.4-mini': 'gpt-5.4-mini'
    })
  })

  it('splitModelMappingObject 只把精确自映射当作最终白名单', () => {
    const parsed = splitModelMappingObject({
      'gpt-5.3-codex': 'gpt-5.3-codex-spark',
      'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark',
      'gpt-5.4': 'gpt-5.4',
      'claude-*': 'claude-sonnet-4-5'
    })

    expect(parsed.allowedModels).toEqual(['gpt-5.3-codex-spark', 'gpt-5.4'])
    expect(parsed.modelMappings).toEqual([
      { from: 'gpt-5.3-codex', to: 'gpt-5.3-codex-spark' },
      { from: 'claude-*', to: 'claude-sonnet-4-5' }
    ])
  })

  it('buildCombinedModelMappingObject 会同时保存最终白名单和显式映射', () => {
    const mapping = buildCombinedModelMappingObject(
      ['gpt-5.3-codex-spark', 'gpt-5.4'],
      [{ from: 'gpt-5.3-codex', to: 'gpt-5.3-codex-spark' }]
    )

    expect(mapping).toEqual({
      'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark',
      'gpt-5.4': 'gpt-5.4',
      'gpt-5.3-codex': 'gpt-5.3-codex-spark'
    })
  })

  it('buildPersistedModelRestriction 在空白名单时仍显式返回空数组', () => {
    const persisted = buildPersistedModelRestriction([], [
      { from: 'gpt-5.4', to: 'gpt-5.4' }
    ])

    expect(persisted).toEqual({
      modelMapping: {
        'gpt-5.4': 'gpt-5.4'
      },
      modelWhitelist: []
    })
  })
})

describe('AG 白名单与映射冲突', () => {
  it('规范空白后拒绝同名非自映射，允许自映射及不同来源规则', () => {
    expect(findModelWhitelistMappingConflict([' sonnet '], [{ from: 'sonnet ', to: 'opus' }])).toBe('sonnet')
    expect(findModelWhitelistMappingConflict(['sonnet'], [{ from: 'sonnet', to: 'sonnet' }, { from: 'alias', to: 'sonnet' }])).toBeUndefined()
    expect(findModelWhitelistMappingConflict(['sonnet'], [{ from: 'sonnet', to: '' }])).toBeUndefined()
  })
})
