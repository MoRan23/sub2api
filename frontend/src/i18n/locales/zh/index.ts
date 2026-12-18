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
import { candyTestsZh } from '../candyTests'
import { attributionZh } from '../modelAttribution'
import { diagnosticDaybreakZh } from '../diagnosticDaybreak'

import { multimodalZh } from '../multimodal'

export default {
  multimodal: multimodalZh,
  qqNotifications,
  subscriptionTopup,
  attribution: attributionZh,
  diagnosticDaybreak: diagnosticDaybreakZh,
  candyTests: candyTestsZh,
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
