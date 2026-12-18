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
