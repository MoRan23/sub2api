import adminAccessKeys from './adminAccessKeys'
import qqNotifications from './qqNotifications'
import subscriptionTopup from './subscriptionTopup'
import mcp from './mcp'
import landing from './landing'
import common from './common'
import dashboard from './dashboard'
import channelMonitorV2 from './channelMonitorV2'
import batchImage from './batchImage'
import admin from './admin'
import misc from './misc'
import { candyTestsEn } from '../candyTests'
import { attributionEn } from '../modelAttribution'
import { diagnosticDaybreakEn } from '../diagnosticDaybreak'

import { multimodalEn } from '../multimodal'

export default {
  groupRates: {
    title: 'Temporary rates', add: 'Add period', start: 'Start', end: 'End (exclusive)',
    active: 'Active', upcoming: 'Upcoming', ended: 'Ended', disabled: 'Disabled',
    rate: 'Temporary rate', minimum: 'Minimum', image: 'Image', video: 'Video',
    hint: 'Personal discounts apply before the minimum. Leave independent media rates blank to keep their usual rates. Peak and channel rules still apply.',
    invalidTime: 'Enter valid site times with the end after the start.',
    invalidRate: 'Enter a temporary rate greater than zero.',
    overlap: 'Enabled periods cannot overlap.',
    enable: 'Enable period', remove: 'Remove period', keep: 'Unchanged', noFloor: 'No minimum'
  },
  multimodal: multimodalEn,
  qqNotifications,
  subscriptionTopup,
  attribution: attributionEn,
  diagnosticDaybreak: diagnosticDaybreakEn,
  candyTests: candyTestsEn,
  adminAccessKeys,
  mcp,
  ...landing,
  ...common,
  ...dashboard,
  ...channelMonitorV2,
  ...batchImage,
  admin,
  ...misc,
}
