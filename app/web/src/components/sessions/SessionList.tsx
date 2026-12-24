import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Plus,
  Loader2,
  X,
  CornerDownRight,
  ListChecks,
  Power,
  Trash2,
} from 'lucide-react'
import { toast } from 'sonner'
import { Trans, useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { listSessions, removeSession, stopSession } from '@/lib/sessions'
import { APIError } from '@/lib/api'
import { listClaudeAccounts } from '@/lib/claudeAccounts'
import { isTerminalSessionState, type Session } from '@/lib/types'
import { useSessionTabs } from '@/stores/sessionTabs'
import { useAuth } from '@/stores/auth'
import { providerIconKey } from '@/lib/providerIcons'
import { BrandAvatar } from '@/components/BrandAvatar'
import { providerVisual, cwdTail } from '@/lib/providers'
import { cn } from '@/lib/utils'
import { SessionRow, SelectIndicator } from './SessionRow'

interface SessionListProps {
  onSpawn: () => void
  onOpen: (session: Session) => void
  /**
   * Render as the full page rather than a fixed-width column — used on
   * phones when no session is open and the list *is* the screen.
   */
  fullWidth?: boolean
}

// orderBy ranks sessions most-recently-used first: by last-opened time
// (recorded per browser when you open a session), falling back to
// started_at for sessions this browser has never opened. Live/ended
// grouping is applied separately by the caller, so this is pure recency.
function orderBy(recents: Record<string, number>) {
  return (a: Session, b: Session): number => {
    const ra = recents[a.id] ?? 0
    const rb = recents[b.id] ?? 0
    if (ra !== rb) return rb - ra
    return new Date(b.started_at).getTime() - new Date(a.started_at).getTime()
  }
}

// Group sessions by parent. A parent_session_id pointing at a row no
// longer in the list (deleted parent) gets promoted to top-level.
function buildTree(sessions: Session[]) {
  const ids = new Set(sessions.map((s) => s.id))
  const childrenOf = new Map<string, Session[]>()
  const tops: Session[] = []
  for (const s of sessions) {
    const parent = s.parent_session_id
    if (parent && ids.has(parent)) {
      const list = childrenOf.get(parent) ?? []
      list.push(s)
      childrenOf.set(parent, list)
    } else {
      tops.push(s)
    }
  }
  // Children oldest-first under each parent so the freshest task run
  // sits closest to the bottom — matches reading order.
  for (const list of childrenOf.values()) {
    list.sort(
      (a, b) =>
        new Date(a.started_at).getTime() - new Date(b.started_at).getTime(),
    )
  }
  return { tops, childrenOf }
}

export function SessionList({ onSpawn, onOpen, fullWidth }: SessionListProps) {
  const { t } = useTranslation()
  const qc = useQueryClient()
  const { data: sessions, isLoading } = useQuery({
    queryKey: ['sessions'],
    queryFn: listSessions,
    refetchInterval: 4_000,
  })
  const { data: claudeAccounts } = useQuery({
    queryKey: ['claude-accounts'],
    queryFn: listClaudeAccounts,
    staleTime: 30_000,
  })
  const accountById = new Map(
    (claudeAccounts ?? []).map((a) => [a.id, a.display_name || a.name]),
  )
  const labelFor = (s: Session): string | undefined => {
    if (s.provider_id !== 'claude') return undefined
    if (!s.claude_account_id)
      return t('web.sessions.accountSwitcher.currentDefault')
    return accountById.get(s.claude_account_id) ?? s.claude_account_id
  }

  const currentId = useSessionTabs((s) => s.currentId)
  const closeTab = useSessionTabs((s) => s.close)
  const recents = useSessionTabs((s) => s.recents)

  // Multi-user: a "mine" filter, shown only once more than one login
  // owns sessions. Ownerless sessions predate owners and belong to the
  // primary admin.
  const me = useAuth((s) => s.username)
  const primary = useAuth((s) => s.primary)
  const [mineOnly, setMineOnly] = useState(false)
  const everything = sessions ?? []
  const multiUser = new Set(everything.map((s) => (s.owner ?? '').toLowerCase())).size > 1
  const isMine = (s: Session) =>
    s.owner ? s.owner.toLowerCase() === (me ?? '').toLowerCase() : primary
  const all = multiUser && mineOnly ? everything.filter(isMine) : everything
  const { tops, childrenOf } = buildTree(all)
  const sortedTops = tops.slice().sort(orderBy(recents))
  const liveTops = sortedTops.filter((s) => !isTerminalSessionState(s.state))
  const endedTops = sortedTops.filter((s) => isTerminalSessionState(s.state))
  const liveCount = all.filter((s) => !isTerminalSessionState(s.state)).length
  const endedCount = all.length - liveCount

  const remove = useMutation({
    mutationFn: (s: Session) => removeSession(s.id),
    onMutate: (s) => closeTab(s.id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['sessions'] })
    },
    onError: (err: Error) =>
      toast.error(t('web.sessions.list.deleteFailedToast'), {
        description: err.message,
      }),
  })

  const handleDelete = (s: Session) => {
    if (!isTerminalSessionState(s.state)) {
      const childCount = childrenOf.get(s.id)?.length ?? 0
      const childNote =
        childCount > 0
          ? t(
              childCount === 1
                ? 'web.sessions.list.childPromoted'
                : 'web.sessions.list.childPromotedPlural',
              { count: childCount },
            )
          : ''
      if (
        !confirm(
          t('web.sessions.list.confirmTerminate', {
            name: s.name || s.provider_id,
          }) + childNote,
        )
      ) {
        return
      }
    }
    remove.mutate(s)
  }

  // ---- Bulk selection -------------------------------------------------
  // Selection is a plain id set; rows toggle membership while select
  // mode is on, and the normal open-on-click behaviour is suspended.
  // Both batch actions fan out the existing single-session endpoints
  // concurrently — the gateway has no bulk API and doesn't need one
  // for a human-sized session list.
  const [selectMode, setSelectMode] = useState(false)
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set())
  const [bulkBusy, setBulkBusy] = useState(false)

  const exitSelect = () => {
    setSelectMode(false)
    setSelected(new Set())
  }
  const toggleSelect = (id: string) =>
    setSelected((prev) => {
      const next = new Set(prev)
      if (next.has(id)) {
        next.delete(id)
      } else {
        next.add(id)
      }
      return next
    })

  // Resolve against the currently visible list so rows hidden by the
  // "mine" filter (or already deleted) can't be acted on invisibly.
  const selectedSessions = all.filter((s) => selected.has(s.id))
  const selectedLive = selectedSessions.filter(
    (s) => !isTerminalSessionState(s.state),
  )
  const allSelected = all.length > 0 && selectedSessions.length === all.length

  const reportBatch = (ok: number, failed: number, okKey: string) => {
    if (ok > 0) toast.success(t(okKey, { count: ok }))
    if (failed > 0) toast.error(t('web.sessions.list.bulkFailedToast', { count: failed }))
  }

  // Runs op over ids concurrently; returns the ids whose op rejected.
  const settle = async (
    ids: string[],
    op: (id: string) => Promise<unknown>,
  ): Promise<string[]> => {
    const results = await Promise.allSettled(ids.map((id) => op(id)))
    return ids.filter((_, i) => results[i].status === 'rejected')
  }

  // A 404 means another client already deleted the row — the desired
  // end state is reached, so it counts as success, not failure.
  const removeIdempotent = async (id: string) => {
    try {
      await removeSession(id)
    } catch (err) {
      if (!(err instanceof APIError && err.status === 404)) throw err
    }
  }

  // Deletes a set of sessions children-first, then parents, skipping
  // any parent whose selected child failed to delete (deleting it
  // anyway would leave the surviving child's parent_session_id
  // dangling). Tabs are closed only for sessions that were actually
  // removed. Returns the ids that were NOT removed. Shared by the
  // bulk-selection Delete and the "clear all ended" header action.
  const deleteInOrder = async (targets: Session[]): Promise<string[]> => {
    const kids = targets.filter((s) => s.parent_session_id)
    const parents = targets.filter((s) => !s.parent_session_id)
    const failedKids = await settle(
      kids.map((s) => s.id),
      removeIdempotent,
    )
    const failedKidSet = new Set(failedKids)
    const blockedParentIds = new Set(
      kids
        .filter((k) => failedKidSet.has(k.id))
        .map((k) => k.parent_session_id as string),
    )
    const failedParents = await settle(
      parents.filter((p) => !blockedParentIds.has(p.id)).map((s) => s.id),
      removeIdempotent,
    )
    const failed = new Set([
      ...failedKids,
      ...failedParents,
      ...parents.filter((p) => blockedParentIds.has(p.id)).map((p) => p.id),
    ])
    for (const s of targets) {
      if (!failed.has(s.id)) closeTab(s.id)
    }
    return [...failed]
  }

  // After a batch: a fully successful one leaves select mode; a
  // partial failure keeps it open with exactly the failed ids still
  // selected, so the operator can retry without re-finding them.
  const finishBatch = (failedIds: string[]) => {
    if (failedIds.length === 0) {
      exitSelect()
    } else {
      setSelected(new Set(failedIds))
    }
  }

  const handleBulkStop = async () => {
    const ids = selectedLive.map((s) => s.id)
    if (ids.length === 0) return
    if (!confirm(t('web.sessions.list.confirmBulkStop', { count: ids.length }))) {
      return
    }
    setBulkBusy(true)
    try {
      const failed = await settle(ids, stopSession)
      reportBatch(
        ids.length - failed.length,
        failed.length,
        'web.sessions.list.bulkStoppedToast',
      )
      finishBatch(failed)
    } finally {
      setBulkBusy(false)
      qc.invalidateQueries({ queryKey: ['sessions'] })
    }
  }

  const handleBulkDelete = async () => {
    if (selectedSessions.length === 0) return
    const liveNote =
      selectedLive.length > 0
        ? t('web.sessions.list.confirmBulkDeleteLiveNote', {
            count: selectedLive.length,
          })
        : ''
    if (
      !confirm(
        t('web.sessions.list.confirmBulkDelete', {
          count: selectedSessions.length,
        }) + liveNote,
      )
    ) {
      return
    }
    setBulkBusy(true)
    try {
      const failed = await deleteInOrder(selectedSessions)
      reportBatch(
        selectedSessions.length - failed.length,
        failed.length,
        'web.sessions.list.bulkDeletedToast',
      )
      finishBatch(failed)
    } finally {
      setBulkBusy(false)
      qc.invalidateQueries({ queryKey: ['sessions'] })
    }
  }

  const renderBranch = (s: Session) => {
    const kids = childrenOf.get(s.id) ?? []
    return (
      <div key={s.id} className="flex flex-col gap-0.5">
        <SessionRow
          session={s}
          active={s.id === currentId}
          onClick={() => (selectMode ? toggleSelect(s.id) : onOpen(s))}
          onDelete={() => handleDelete(s)}
          accountLabel={labelFor(s)}
          selectMode={selectMode}
          selected={selected.has(s.id)}
        />
        {kids.map((c) => (
          <ChildRow
            key={c.id}
            session={c}
            active={c.id === currentId}
            onClick={() => (selectMode ? toggleSelect(c.id) : onOpen(c))}
            onDelete={() => handleDelete(c)}
            selectMode={selectMode}
            selected={selected.has(c.id)}
          />
        ))}
      </div>
    )
  }

  return (
    <aside
      className={cn(
        'border-r border-border flex flex-col bg-background',
        fullWidth ? 'w-full flex-1' : 'w-72 shrink-0',
      )}
    >
      <div className="h-14 px-3 flex items-center justify-between border-b border-border">
        <div className="flex items-baseline gap-1.5">
          <span className="text-[11px] font-semibold tracking-[0.12em] uppercase text-muted-foreground">
            {t('web.sessions.list.title')}
          </span>
          <span className="text-[11px] text-muted-foreground/60 font-mono">
            · {all.length}
          </span>
          {multiUser && (
            <button
              type="button"
              onClick={() => setMineOnly((v) => !v)}
              className="ml-1 text-[10px] px-1.5 py-px rounded border border-border/60 text-muted-foreground hover:text-foreground"
              aria-pressed={mineOnly}
            >
              {mineOnly ? t('web.sessions.list.showMine') : t('web.sessions.list.showAll')}
            </button>
          )}
        </div>
        <div className="flex items-center gap-1">
          {/* Kept mounted while selectMode is on even if the list goes
              empty (filter flip, concurrent deletes) — it is the only
              way out of selection mode. */}
          {(all.length > 0 || selectMode) && (
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={() => (selectMode ? exitSelect() : setSelectMode(true))}
                  aria-label={t('web.sessions.list.selectAria')}
                  aria-pressed={selectMode}
                  className={cn('size-6', selectMode && 'text-foreground bg-card')}
                >
                  <ListChecks className="size-3.5" />
                </Button>
              </TooltipTrigger>
              <TooltipContent>{t('web.sessions.list.selectTooltip')}</TooltipContent>
            </Tooltip>
          )}
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="icon"
                onClick={onSpawn}
                aria-label={t('web.sessions.list.newAria')}
                className="size-6"
              >
                <Plus className="size-3.5" />
              </Button>
            </TooltipTrigger>
            <TooltipContent>
              {t('web.sessions.list.newTooltip')}{' '}
              <kbd className="ml-1">⌘N</kbd>
            </TooltipContent>
          </Tooltip>
        </div>
      </div>

      {selectMode && (
        <div className="px-3 py-2 border-b border-border flex items-center gap-2">
          <button
            type="button"
            onClick={() =>
              setSelected(
                allSelected ? new Set() : new Set(all.map((s) => s.id)),
              )
            }
            className="flex items-center gap-1.5 text-[11px] text-muted-foreground hover:text-foreground"
          >
            <SelectIndicator selected={allSelected} />
            {t('web.sessions.list.selectAllLabel')}
          </button>
          <span className="text-[11px] text-muted-foreground/70 font-mono flex-1">
            {t('web.sessions.list.selectionCount', {
              count: selectedSessions.length,
            })}
          </span>
          <Button
            variant="ghost"
            size="sm"
            onClick={handleBulkStop}
            disabled={bulkBusy || selectedLive.length === 0}
            className="h-6 px-2 text-[11px] gap-1 text-muted-foreground hover:text-destructive"
          >
            {bulkBusy ? (
              <Loader2 className="size-3 animate-spin" />
            ) : (
              <Power className="size-3" />
            )}
            {t('web.sessions.list.bulkStop', { count: selectedLive.length })}
          </Button>
          <Button
            variant="ghost"
            size="sm"
            onClick={handleBulkDelete}
            disabled={bulkBusy || selectedSessions.length === 0}
            className="h-6 px-2 text-[11px] gap-1 text-muted-foreground hover:text-destructive"
          >
            <Trash2 className="size-3" />
            {t('web.sessions.list.bulkDelete', {
              count: selectedSessions.length,
            })}
          </Button>
        </div>
      )}

      <ScrollArea className="flex-1">
        <div className="p-1.5 flex flex-col gap-0.5">
          {isLoading && (
            <div className="flex items-center gap-2 px-2 py-3 text-[12px] text-muted-foreground">
              <Loader2 className="size-3.5 animate-spin" />
              {t('web.sessions.list.loading')}
            </div>
          )}
          {!isLoading && all.length === 0 && (
            <div className="px-3 py-6 text-center text-[12px] text-muted-foreground">
              {t('web.sessions.list.emptyTitle')}
              <br />
              <Trans
                i18nKey="web.sessions.list.emptyHint"
                values={{ kbd: '⌘N' }}
                components={{ 0: <kbd /> }}
              />
            </div>
          )}

          {liveTops.map(renderBranch)}

          {endedTops.length > 0 && (
            <div className="px-2 py-1.5 mt-1 flex items-center justify-between gap-2">
              <span className="text-[10px] uppercase tracking-wider text-muted-foreground/60">
                {t('web.sessions.list.endedHeader', { count: endedCount })}
              </span>
              {endedCount > 1 && (
                <button
                  type="button"
                  onClick={async () => {
                    if (
                      !confirm(
                        t('web.sessions.list.confirmClearAll', {
                          count: endedCount,
                        }),
                      )
                    )
                      return
                    const endedAll = all.filter((s) =>
                      isTerminalSessionState(s.state),
                    )
                    const failed = await deleteInOrder(endedAll)
                    reportBatch(
                      endedAll.length - failed.length,
                      failed.length,
                      'web.sessions.list.bulkDeletedToast',
                    )
                    qc.invalidateQueries({ queryKey: ['sessions'] })
                  }}
                  className="text-[10px] text-muted-foreground/70 hover:text-destructive transition-colors"
                >
                  {t('web.sessions.list.clearAll')}
                </button>
              )}
            </div>
          )}
          {endedTops.map(renderBranch)}
        </div>
      </ScrollArea>

      <div className="px-3 py-2 border-t border-border text-[10px] text-muted-foreground/60 font-mono">
        {t('web.sessions.list.footer', { live: liveCount, ended: endedCount })}
      </div>
    </aside>
  )
}

interface ChildRowProps {
  session: Session
  active?: boolean
  onClick: () => void
  onDelete: () => void
  selectMode?: boolean
  selected?: boolean
}

// ChildRow is the compact, indented row for sessions whose parent_session_id
// points at a row in the list — typically Tasks-spawned shells. Keeps the
// project's grouping visible without taking the full vertical real estate
// of a top-level row.
function ChildRow({
  session,
  active,
  onClick,
  onDelete,
  selectMode,
  selected,
}: ChildRowProps) {
  const { t } = useTranslation()
  const visual = providerVisual(session.provider_id)
  const dot =
    session.state === 'running'
      ? 'bg-state-running'
      : session.state === 'idle' || session.state === 'pending'
        ? 'bg-state-idle'
        : session.exit_code != null && session.exit_code !== 0
          ? 'bg-state-failed'
          : 'bg-muted-foreground/60'
  const deleteTitle =
    session.state === 'ended' || session.state === 'stopped'
      ? t('web.sessions.list.row.titleRemove')
      : t('web.sessions.list.row.titleTerminate')
  return (
    <div
      role="button"
      tabIndex={0}
      onClick={onClick}
      onKeyDown={(e) => {
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault()
          onClick()
        }
      }}
      aria-pressed={selectMode ? selected : undefined}
      className={cn(
        'group relative flex items-center gap-1.5 pl-3 pr-1.5 py-1 rounded-md cursor-pointer transition-colors',
        'border border-transparent ml-3',
        selectMode && selected
          ? 'bg-accent/10 border-accent/40'
          : active
            ? 'bg-card border-border'
            : 'hover:bg-card/60 hover:border-border/60',
      )}
    >
      {selectMode && <SelectIndicator selected={selected} />}
      <CornerDownRight className="size-3 text-muted-foreground/40 shrink-0" />
      <BrandAvatar
        iconKey={providerIconKey(session.provider_id)}
        fallbackLetter={visual.letter}
        size={16}
        title={visual.name}
        className="rounded-sm"
      />
      <span
        className={cn(
          'size-1.5 rounded-full shrink-0',
          dot,
          session.state === 'running' && 'animate-pulse',
        )}
      />
      <span className="text-[11.5px] truncate flex-1 text-foreground/90">
        {session.name || cwdTail(session.cwd)}
      </span>
      {!selectMode && (
      <button
        type="button"
        onClick={(e) => {
          e.stopPropagation()
          onDelete()
        }}
        aria-label={t('web.sessions.list.row.deleteAria')}
        title={deleteTitle}
        className={cn(
          'size-4 rounded-sm flex items-center justify-center shrink-0',
          'text-muted-foreground/40 hover:text-destructive hover:bg-destructive/10',
          'opacity-0 group-hover:opacity-100 focus-visible:opacity-100 transition-opacity',
        )}
      >
        <X className="size-2.5" />
      </button>
      )}
    </div>
  )
}
