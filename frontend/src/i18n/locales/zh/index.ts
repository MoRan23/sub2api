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
  groupRates: {
    title: '临时时段倍率', add: '添加时段', start: '开始时间', end: '结束时间（不含）',
    active: '生效中', upcoming: '未开始', ended: '已结束', disabled: '已停用',
    rate: '临时倍率', minimum: '最低倍率', image: '图片', video: '视频',
    hint: '专属折扣按原比例保留，再应用最低倍率。独立图片、视频倍率留空时沿用平时价。高峰和渠道规则照常生效。',
    invalidTime: '请按站点时区填写有效时间，结束时间须晚于开始时间。',
    invalidRate: '临时倍率必须大于 0。',
    overlap: '已启用的时段不能重叠。',
    enable: '启用时段', remove: '删除时段', keep: '沿用平时价', noFloor: '不限'
  },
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
