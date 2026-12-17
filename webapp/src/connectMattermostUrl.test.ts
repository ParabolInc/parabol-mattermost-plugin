import connectMattermostUrl from './connectMattermostUrl'

const pluginConfig = (parabolurl?: string) => ({'co.parabol.action': {parabolurl}})

test('links to the Parabol connect page for this Mattermost server', () => {
  expect(connectMattermostUrl({
    ServiceSettings: {SiteURL: 'https://chat.example.com/'},
    PluginSettings: {Plugins: pluginConfig('https://action.parabol.co/')},
  })).toBe('https://action.parabol.co/mattermost/connect?server=https%3A%2F%2Fchat.example.com')
})

test('has no link until both URLs are saved', () => {
  expect(connectMattermostUrl({
    ServiceSettings: {SiteURL: 'https://chat.example.com'},
    PluginSettings: {Plugins: pluginConfig('')},
  })).toBeNull()
  expect(connectMattermostUrl({
    ServiceSettings: {SiteURL: ''},
    PluginSettings: {Plugins: pluginConfig('https://action.parabol.co')},
  })).toBeNull()
  expect(connectMattermostUrl(undefined)).toBeNull()
})
