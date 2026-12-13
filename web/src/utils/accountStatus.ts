import { fmtLeft } from '@/api/client'

export type PrimaryAccountStatus =
  | 'ready'
  | 'balance'
  | 'cooldown'
  | 'restricted'
  | 'breaker'
  | 'revoked'
  | 'disabled'
  | 'other'

export type AccountStatusFilter =
  | 'all'
  | PrimaryAccountStatus
  | 'modelCooldown'
  | 'low'

const BALANCE_ERROR_RE =
  /14018|额度已用尽|额度耗尽|积分不足|余额不足|insufficient\s*credit|insufficient\s*balance|out\s*of\s*credit|credit\s*exhausted|http\s*402/i

export function isRevoked(a: any): boolean {
  return Boolean(a?.tokenExpired || a?.needRelogin || a?.expiresIn === 'expired')
}

export function isRestricted(a: any, nowSec = Date.now() / 1000): boolean {
  return Number(a?.restrictedFor || 0) > 0 || Number(a?.restrictedUntil || 0) > nowSec
}

export function isBreaker(a: any, nowSec = Date.now() / 1000): boolean {
  return Number(a?.breakerFor || 0) > 0 || Number(a?.breakerUntil || 0) > nowSec
}

export function isInCooldown(a: any, nowSec = Date.now() / 1000): boolean {
  return (
    Boolean(a?.inCooldown) ||
    Number(a?.cooldownFor || 0) > 0 ||
    Number(a?.cooldownUntil || 0) > nowSec ||
    Number(a?.balanceFor || 0) > 0 ||
    Number(a?.balanceUntil || 0) > nowSec
  )
}

export function isBalanceCooled(a: any, nowSec = Date.now() / 1000): boolean {
  if (Number(a?.balanceFor || 0) > 0 || Number(a?.balanceUntil || 0) > nowSec) {
    return true
  }
  if (!isInCooldown(a, nowSec) || isRestricted(a, nowSec) || isBreaker(a, nowSec)) {
    return false
  }
  const errText = `${a?.lastError || ''} ${a?.lastErrorDetail || ''}`
  return BALANCE_ERROR_RE.test(errText)
}

export function isLowCredits(a: any): boolean {
  const r = a?.credits?.remain
  return r != null && Number(r) < 20
}

export function activeModelCooldownEntries(a: any): [string, number][] {
  const mc = a?.modelCooldowns
  if (!mc || typeof mc !== 'object') return []
  return Object.entries(mc)
    .map(([m, sec]) => [m, Number(sec || 0)] as [string, number])
    .filter(([, sec]) => sec > 0)
    .sort((x, y) => y[1] - x[1])
}

export function hasModelCooldown(a: any): boolean {
  return activeModelCooldownEntries(a).length > 0
}

/**
 * Mutually exclusive primary status classification matching backend Account.Ready("", now).
 * Invariant across any list:
 *   ready + balance + cooldown + restricted + breaker + revoked + disabled + other === list.length
 */
export function primaryStatusOf(a: any, nowSec = Date.now() / 1000): PrimaryAccountStatus {
  if (a?.ready) return 'ready'
  if (isRevoked(a)) return 'revoked'
  if (!a?.enabled) return 'disabled'
  if (isRestricted(a, nowSec)) return 'restricted'
  if (isBreaker(a, nowSec)) return 'breaker'
  if (isBalanceCooled(a, nowSec)) return 'balance'
  if (isInCooldown(a, nowSec)) return 'cooldown'
  return 'other'
}

export function primaryStatusRank(a: any, nowSec = Date.now() / 1000): number {
  switch (primaryStatusOf(a, nowSec)) {
    case 'ready':
      return 7
    case 'cooldown':
      return 5
    case 'balance':
      return 4
    case 'restricted':
      return 3
    case 'breaker':
      return 2
    case 'other':
      return 1
    case 'disabled':
      return 0
    case 'revoked':
      return -1
  }
}

export interface AccountStatusCounts {
  total: number
  ready: number
  balance: number
  cooldown: number
  restricted: number
  breaker: number
  revoked: number
  disabled: number
  other: number
  coolingTotal: number
  modelCooldown: number
  low: number
}

export function countAccountStatuses(list: any[], nowSec = Date.now() / 1000): AccountStatusCounts {
  const c: AccountStatusCounts = {
    total: list.length,
    ready: 0,
    balance: 0,
    cooldown: 0,
    restricted: 0,
    breaker: 0,
    revoked: 0,
    disabled: 0,
    other: 0,
    coolingTotal: 0,
    modelCooldown: 0,
    low: 0
  }
  for (const a of list) {
    const st = primaryStatusOf(a, nowSec)
    c[st]++
    if (hasModelCooldown(a)) c.modelCooldown++
    if (isLowCredits(a)) c.low++
  }
  c.coolingTotal = c.balance + c.cooldown + c.restricted + c.breaker
  return c
}

export function matchesStatusFilter(
  a: any,
  filter: AccountStatusFilter,
  nowSec = Date.now() / 1000
): boolean {
  switch (filter) {
    case 'all':
      return true
    case 'modelCooldown':
      return hasModelCooldown(a)
    case 'low':
      return isLowCredits(a)
    default:
      return primaryStatusOf(a, nowSec) === filter
  }
}

export function accountBadgeOf(
  a: any,
  nowSec = Date.now() / 1000
): { label: string; cls: string } {
  const st = primaryStatusOf(a, nowSec)
  switch (st) {
    case 'ready':
      return {
        label: '正常',
        cls: 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
      }
    case 'revoked':
      return {
        label: '凭证失效',
        cls: a?.enabled
          ? 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
          : 'bg-gray-100 text-gray-500 dark:bg-dark-700 dark:text-dark-300'
      }
    case 'disabled':
      return {
        label: '已停用',
        cls: 'bg-gray-100 text-gray-500 dark:bg-dark-700 dark:text-dark-300'
      }
    case 'restricted': {
      const left = fmtLeft(
        a?.restrictedFor || Math.max(0, Number(a?.restrictedUntil || 0) - nowSec)
      )
      return {
        label: left ? `403冷却 ${left}` : '403冷却',
        cls: 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
      }
    }
    case 'breaker': {
      const left = fmtLeft(a?.breakerFor || Math.max(0, Number(a?.breakerUntil || 0) - nowSec))
      return {
        label: left ? `熔断 ${left}` : '熔断中',
        cls: 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
      }
    }
    case 'balance': {
      const left = fmtLeft(
        a?.balanceFor || a?.cooldownFor || Math.max(0, Number(a?.cooldownUntil || 0) - nowSec)
      )
      return {
        label: left ? `额度冷却 ${left}` : '额度冷却',
        cls: 'bg-orange-100 text-orange-700 dark:bg-orange-900/30 dark:text-orange-300'
      }
    }
    case 'cooldown': {
      const left = fmtLeft(a?.cooldownFor || Math.max(0, Number(a?.cooldownUntil || 0) - nowSec))
      return {
        label: left ? `限流 ${left}` : '限流冷却',
        cls: 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
      }
    }
    default:
      if (a?.reserveBlocked) {
        return {
          label: `保留停派 (${a.reserveCredits ?? 0})`,
          cls: 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
        }
      }
      return {
        label: '不可用',
        cls: 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-dark-300'
      }
  }
}

export function modelCooldownSummary(a: any): string {
  const entries = activeModelCooldownEntries(a)
  if (!entries.length) return ''
  if (entries.length === 1) {
    const [, sec] = entries[0]
    const left = fmtLeft(sec)
    return left ? `1 模型冷却 ${left}` : '1 模型冷却'
  }
  return `${entries.length} 模型冷却`
}

export function modelCooldownTooltip(a: any): string {
  const entries = activeModelCooldownEntries(a)
  if (!entries.length) return ''
  return entries.map(([m, sec]) => `${m}: ${fmtLeft(sec) || `${sec}s`}`).join('\n')
}
