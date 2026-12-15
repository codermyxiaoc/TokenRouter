// 仅补充模型广场的能力信息，使用映射后的真实模型名，不参与权限与选路。
export function supportsImageInputDeclaration(platform: string, type: string) {
  if (platform === 'openai') return ['apikey', 'oauth', 'setup-token'].includes(type)
  return type === 'apikey' && ['deepseek', 'opencode_go', 'command_code'].includes(platform)
}

export function normalizeImageInputModels(raw: unknown): string[] {
  if (!Array.isArray(raw)) return []
  const unique = new Map<string, string>()
  for (const item of raw) {
    if (typeof item !== 'string') continue
    const id = item.trim()
    const key = id.toLowerCase()
    if (id && !unique.has(key)) unique.set(key, id)
  }
  return [...unique.values()]
}
