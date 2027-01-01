import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { PageHead } from '@/components/page-head'
import { PANEL } from '@/components/table-kit'
import { getRefusal, getRefusals, setRefusalAuditLimit } from '@/api/credentials'
import { extractErrorMessage } from '@/lib/utils'

const TH = 'px-3 py-2 text-left text-[10.5px] font-semibold text-ink-3'
const TD = 'px-3 py-2 align-top text-[11.5px]'

/** 拒答审计日志：列表 + 点击展开请求原文 + 保留条数设置 */
export function RefusalLogPage() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const list = useQuery({ queryKey: ['refusals'], queryFn: getRefusals })
  const [openId, setOpenId] = useState<string | null>(null)
  const detail = useQuery({
    queryKey: ['refusal', openId],
    queryFn: () => getRefusal(openId!),
    enabled: openId !== null,
  })
  const [draft, setDraft] = useState<string | null>(null)
  const save = useMutation({
    mutationFn: setRefusalAuditLimit,
    onSuccess: (d) => toast.success(d.message),
    onError: (e) => toast.error(extractErrorMessage(e)),
    onSettled: () => {
      setDraft(null)
      setOpenId(null)
      queryClient.removeQueries({ queryKey: ['refusal'] })
      return queryClient.invalidateQueries({ queryKey: ['refusals'] })
    },
  })

  const limit = draft ?? String(list.data?.limit ?? '')
  const entries = list.data?.entries ?? []

  return (
    <div>
      <PageHead
        crumb={[t('dashboard.navSystem'), t('dashboard.navRefusals')]}
        title={t('dashboard.navRefusals')}
        note={t('refusals.note')}
        actions={
          <form
            className="flex items-center gap-2 text-[11.5px]"
            onSubmit={(e) => {
              e.preventDefault()
              const n = Number(limit)
              if (limit.trim() === '' || !Number.isInteger(n) || n < 0) {
                toast.error(t('refusals.invalidLimit'))
                return
              }
              save.mutate(n)
            }}
          >
            <label htmlFor="refusal-limit">{t('refusals.limit')}</label>
            <input
              id="refusal-limit"
              type="number"
              min={0}
              className="h-8 w-24 rounded-md border border-hairline bg-surface px-2 font-mono"
              value={limit}
              onChange={(e) => setDraft(e.target.value)}
            />
            <Button type="submit" variant="ghost" disabled={draft === null || save.isPending}>
              {t('refusals.save')}
            </Button>
            <Button type="button" variant="ghost" onClick={() => list.refetch()} aria-label={t('refusals.refresh')}>
              <RefreshCw aria-hidden="true" />
            </Button>
          </form>
        }
      />

      <div className={`${PANEL} overflow-x-auto`}>
        {entries.length === 0 ? (
          <p className="p-6 text-center text-[12px] text-ink-3">
            {list.isError ? t('common.loadFailed') : t('refusals.empty')}
          </p>
        ) : (
          <table className="w-full">
            <thead>
              <tr className="border-b border-hairline">
                {['time', 'model', 'account', 'apiKey', 'messages', 'intercepted', 'reason'].map((k) => (
                  <th key={k} className={TH}>{t(`refusals.${k}`)}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => (
                <tr
                  key={e.id}
                  tabIndex={0}
                  className="cursor-pointer border-b border-hairline hover:bg-surface-3"
                  onClick={() => setOpenId(openId === e.id ? null : e.id)}
                  onKeyDown={(ev) => ev.key === 'Enter' && setOpenId(openId === e.id ? null : e.id)}
                >
                  <td className={`${TD} whitespace-nowrap font-mono`}>{new Date(e.time).toLocaleString()}</td>
                  <td className={`${TD} font-mono`}>{e.model}</td>
                  <td className={TD}>#{e.credentialId}</td>
                  <td className={TD}>{e.apiKeyId === null ? '—' : `#${e.apiKeyId}`}</td>
                  <td className={TD}>{e.messageCount}</td>
                  <td className={TD}>{e.intercepted}</td>
                  <td className={TD}>{e.reason}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      {openId !== null && (
        <div className={`${PANEL} mt-4 p-4`}>
          {detail.data ? (
            <>
              <p className="mb-2 break-all text-[11px] text-ink-3">
                {t('refusals.session')}: {detail.data.entry.session}
              </p>
              <pre className="max-h-[60vh] overflow-auto whitespace-pre-wrap break-all font-mono text-[11px]">
                {pretty(detail.data.request)}
              </pre>
            </>
          ) : (
            <p className="text-[12px] text-ink-3">{detail.isError ? t('common.loadFailed') : '…'}</p>
          )}
        </div>
      )}
    </div>
  )
}

function pretty(raw: string): string {
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
}
