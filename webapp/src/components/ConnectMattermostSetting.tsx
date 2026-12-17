import React from 'react'

import connectMattermostUrl, {AdminConsoleConfig} from '../connectMattermostUrl'

type Props = {
  config?: AdminConsoleConfig
}

const ConnectMattermostSetting = ({config}: Props) => {
  const connectUrl = connectMattermostUrl(config)
  if (!connectUrl) {
    return (
      <div className='help-text'>
        {'Save the Parabol URL and the Mattermost Site URL to get the link for connecting this server to a Parabol organization.'}
      </div>
    )
  }
  return (
    <div>
      <a
        href={connectUrl}
        target='_blank'
        rel='noopener noreferrer'
      >
        {'Connect this Mattermost server to a Parabol organization'}
      </a>
      <div className='help-text'>
        {'Without an API token, a Parabol organization admin opens this link once. Each Mattermost user then signs in to Parabol from the plugin.'}
      </div>
    </div>
  )
}

export default ConnectMattermostSetting
