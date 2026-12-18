import { useI18n } from 'vue-i18n'

export function useMediaTier() {
  const { t } = useI18n()
  function label(key: string) {
    const bucket = /^up to (\d+)$/.exec(key)
    if (bucket) return t('multimodal.pixels', { number: bucket[1] })
    const reference = /^(.+) \/ (true|false)$/.exec(key)
    if (reference) return reference[1] + ' · ' + t(reference[2] === 'true' ? 'multimodal.yes' : 'multimodal.no')
    if (!/^(?:(?:peak|off_peak|long_context)\.)*(?:input|output|cache_write|cache_read|default|above)$/.test(key)) return key
    return key.split('.').map(part => t('multimodal.' + part)).join(' · ')
  }
  function syncIssue(codes: string[]) {
    return codes.map(code => t('multimodal.issues.' + code, t('multimodal.syncFailed'))).join(' / ')
  }
  return { label, syncIssue }
}
