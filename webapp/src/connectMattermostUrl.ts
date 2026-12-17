import manifest from './manifest'

export type AdminConsoleConfig = {
  ServiceSettings?: {SiteURL?: string}
  PluginSettings?: {Plugins?: Record<string, {parabolurl?: string} | undefined>}
}

const connectMattermostUrl = (config: AdminConsoleConfig | undefined) => {
  const parabolUrl = config?.PluginSettings?.Plugins?.[manifest.id]?.parabolurl?.trim().replace(/\/+$/, '')
  const siteUrl = config?.ServiceSettings?.SiteURL?.trim().replace(/\/+$/, '')
  if (!parabolUrl || !siteUrl) {
    return null
  }
  return `${parabolUrl}/mattermost/connect?server=${encodeURIComponent(siteUrl)}`
}

export default connectMattermostUrl
