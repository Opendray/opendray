import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:go_router/go_router.dart';
import 'package:intl/intl.dart';
import 'package:opendray/core/api/api_exception.dart';
import 'package:opendray/core/api/models.dart';
import 'package:opendray/core/api/sessions_api.dart';
import 'package:opendray/core/i18n/strings.g.dart';
import 'package:opendray/core/providers/provider_visual.dart';
import 'package:opendray/core/session_recents/recents_controller.dart';
import 'package:opendray/core/widgets/brand_avatar.dart';
import 'package:opendray/features/sessions/session_action_sheet.dart';
import 'package:opendray/features/sessions/spawn_session_sheet.dart';
import 'package:path/path.dart' as p;

// Sessions home — full CRUD over the multi-CLI session pool.
//   • Filter chips above the list narrow by lifecycle state.
//   • FAB (bottom-right) opens the spawn-new-session sheet.
//   • Tap a card → /session/:id (detail / actions / future
//     terminal view).
//   • Long-press OR "..." menu on a card → state-aware action
//     sheet (Stop / Restart / Delete).
//   • Checklist app-bar button → bulk-selection mode: tap cards to
//     pick several, then stop or delete them in one go (mirrors the
//     web session list's bulk bar).
class SessionsScreen extends ConsumerStatefulWidget {
  const SessionsScreen({super.key});

  @override
  ConsumerState<SessionsScreen> createState() => _SessionsScreenState();
}

class _SessionsScreenState extends ConsumerState<SessionsScreen> {
  _Filter _filter = _Filter.all;
  bool _selecting = false;
  final Set<String> _selected = {};
  bool _bulkBusy = false;

  Future<void> _onSpawn() async {
    final created = await SpawnSessionSheet.show(context);
    if (!mounted) return;
    if (created != null) {
      ref.invalidate(sessionsListProvider);
      unawaited(context.push('/session/${created.id}'));
    }
  }

  Future<void> _onAction(SessionSummary session) async {
    final result = await SessionActionSheet.show(context, session: session);
    if (!mounted) return;
    if (result != null) {
      ref.invalidate(sessionsListProvider);
    }
  }

  void _exitSelection() {
    setState(() {
      _selecting = false;
      _selected.clear();
    });
  }

  void _toggleSelected(String id) {
    setState(() {
      if (!_selected.remove(id)) _selected.add(id);
    });
  }

  // The gateway has no bulk endpoint; both actions fan out the
  // existing per-session calls concurrently and report one summary
  // snack bar — same shape as the web list's bulk bar. Returns the
  // ids whose call failed.
  Future<List<String>> _fanOut(
    List<SessionSummary> targets,
    Future<void> Function(SessionsApi api, String id) op,
  ) async {
    final api = ref.read(sessionsApiProvider);
    final failed = <String>[];
    await Future.wait(targets.map((s) async {
      try {
        await op(api, s.id);
      } on Object {
        failed.add(s.id);
      }
    }));
    return failed;
  }

  // A 404 means another client already deleted the row — the desired
  // end state is reached, so it counts as success, not failure.
  Future<void> _deleteIdempotent(SessionsApi api, String id) async {
    try {
      await api.delete(id);
    } on ApiException catch (e) {
      if (e.statusCode != 404) rethrow;
    }
  }

  // After a batch: full success leaves selection mode; a partial
  // failure keeps it open with exactly the failed ids still selected,
  // so the operator can retry without re-finding them.
  void _finishBatch(List<String> failedIds) {
    if (failedIds.isEmpty) {
      _exitSelection();
    } else {
      setState(() {
        _selected
          ..clear()
          ..addAll(failedIds);
      });
    }
    ref.invalidate(sessionsListProvider);
  }

  void _showBulkResult(int ok, int failed, String Function(int n) okMsg) {
    if (!mounted) return;
    final messenger = ScaffoldMessenger.of(context);
    if (ok > 0) {
      messenger.showSnackBar(SnackBar(content: Text(okMsg(ok))));
    }
    if (failed > 0) {
      messenger.showSnackBar(
        SnackBar(content: Text(t.sessions.multiSelect.partialFailed(n: failed))),
      );
    }
  }

  Future<bool> _confirmBulk({
    required String title,
    required String message,
    required String confirmLabel,
  }) async {
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: Text(title),
        content: Text(message),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(ctx).pop(false),
            child: Text(t.common.cancel),
          ),
          FilledButton(
            style: FilledButton.styleFrom(
              backgroundColor: Theme.of(ctx).colorScheme.error,
              foregroundColor: Theme.of(ctx).colorScheme.onError,
            ),
            onPressed: () => Navigator.of(ctx).pop(true),
            child: Text(confirmLabel),
          ),
        ],
      ),
    );
    return ok ?? false;
  }

  Future<void> _bulkStop(List<SessionSummary> selected) async {
    final live = selected.where((s) => s.isLive).toList();
    if (live.isEmpty || _bulkBusy) return;
    final ok = await _confirmBulk(
      title: t.sessions.multiSelect.confirmStopTitle,
      message: t.sessions.multiSelect.confirmStop(n: live.length),
      confirmLabel: t.sessions.multiSelect.stop,
    );
    if (!ok || !mounted) return;
    setState(() => _bulkBusy = true);
    final failed = await _fanOut(live, (api, id) => api.stop(id));
    if (!mounted) return;
    setState(() => _bulkBusy = false);
    _showBulkResult(
      live.length - failed.length,
      failed.length,
      (n) => t.sessions.multiSelect.doneStopped(n: n),
    );
    _finishBatch(failed);
  }

  Future<void> _bulkDelete(List<SessionSummary> selected) async {
    if (selected.isEmpty || _bulkBusy) return;
    final liveCount = selected.where((s) => s.isLive).length;
    final liveNote = liveCount > 0
        ? t.sessions.multiSelect.confirmDeleteLiveNote(n: liveCount)
        : '';
    final ok = await _confirmBulk(
      title: t.sessions.multiSelect.confirmDeleteTitle,
      message: t.sessions.multiSelect.confirmDelete(n: selected.length) + liveNote,
      confirmLabel: t.sessions.multiSelect.delete,
    );
    if (!ok || !mounted) return;
    setState(() => _bulkBusy = true);
    // Children before parents, and a parent whose selected child
    // failed to delete is skipped (deleting it anyway would leave the
    // surviving child's parent_session_id dangling) — mirrors the web
    // list's ordering.
    final kids =
        selected.where((s) => (s.parentSessionId ?? '').isNotEmpty).toList();
    final parents =
        selected.where((s) => (s.parentSessionId ?? '').isEmpty).toList();
    final failedKids = await _fanOut(kids, _deleteIdempotent);
    final blockedParentIds = kids
        .where((k) => failedKids.contains(k.id))
        .map((k) => k.parentSessionId)
        .toSet();
    final failedParents = await _fanOut(
      parents.where((p) => !blockedParentIds.contains(p.id)).toList(),
      _deleteIdempotent,
    );
    final failed = [
      ...failedKids,
      ...failedParents,
      ...parents.where((p) => blockedParentIds.contains(p.id)).map((p) => p.id),
    ];
    if (!mounted) return;
    setState(() => _bulkBusy = false);
    _showBulkResult(
      selected.length - failed.length,
      failed.length,
      (n) => t.sessions.multiSelect.doneDeleted(n: n),
    );
    _finishBatch(failed);
  }

  @override
  Widget build(BuildContext context) {
    final async = ref.watch(sortedSessionsListProvider);
    // The selection app bar and select-all act on what the operator can
    // currently see, so ids hidden by the active filter chip are never
    // stopped or deleted invisibly.
    final visibleAll = (async.valueOrNull ?? const <SessionSummary>[])
        .where((s) => _filter.matches(s))
        .toList();
    final selectedSessions =
        visibleAll.where((s) => _selected.contains(s.id)).toList();

    final filterBar = PreferredSize(
      preferredSize: const Size.fromHeight(48),
      child: _FilterBar(
        value: _filter,
        onChanged: (f) => setState(() => _filter = f),
      ),
    );

    return Scaffold(
      appBar: _selecting
          ? AppBar(
              leading: IconButton(
                icon: const Icon(Icons.close),
                tooltip: t.common.close,
                onPressed: _bulkBusy ? null : _exitSelection,
              ),
              title: Text(
                t.sessions.multiSelect.title(n: selectedSessions.length),
              ),
              actions: [
                IconButton(
                  icon: const Icon(Icons.select_all),
                  tooltip: t.sessions.multiSelect.selectAll,
                  onPressed: visibleAll.isEmpty
                      ? null
                      : () => setState(() {
                            // Compare the VISIBLE intersection, not the
                            // raw id set — _selected can hold stale ids
                            // of rows hidden by a filter change or
                            // removed by a refresh.
                            if (selectedSessions.length ==
                                visibleAll.length) {
                              _selected.clear();
                            } else {
                              _selected
                                ..clear()
                                ..addAll(visibleAll.map((s) => s.id));
                            }
                          }),
                ),
                IconButton(
                  icon: const Icon(Icons.stop_circle_outlined),
                  tooltip: t.sessions.multiSelect.stop,
                  onPressed:
                      !_bulkBusy && selectedSessions.any((s) => s.isLive)
                          ? () => _bulkStop(selectedSessions)
                          : null,
                ),
                IconButton(
                  icon: const Icon(Icons.delete_outline),
                  tooltip: t.sessions.multiSelect.delete,
                  onPressed: !_bulkBusy && selectedSessions.isNotEmpty
                      ? () => _bulkDelete(selectedSessions)
                      : null,
                ),
              ],
              bottom: filterBar,
            )
          : AppBar(
              title: Text(t.sessions.title),
              actions: [
                IconButton(
                  icon: const Icon(Icons.checklist),
                  tooltip: t.sessions.multiSelect.enter,
                  onPressed: visibleAll.isEmpty
                      ? null
                      : () => setState(() => _selecting = true),
                ),
                IconButton(
                  icon: const Icon(Icons.refresh),
                  tooltip: t.sessions.refresh,
                  onPressed: async.isLoading
                      ? null
                      : () => ref.invalidate(sessionsListProvider),
                ),
              ],
              bottom: filterBar,
            ),
      body: RefreshIndicator(
        onRefresh: () async => ref.refresh(sortedSessionsListProvider.future),
        child: async.when(
          data: (sessions) {
            final visible =
                sessions.where((s) => _filter.matches(s)).toList();
            if (visible.isEmpty) {
              return _EmptyState(
                hasAny: sessions.isNotEmpty,
                filter: _filter,
              );
            }
            return ListView.separated(
              padding: const EdgeInsets.fromLTRB(16, 12, 16, 96),
              itemCount: visible.length,
              separatorBuilder: (_, __) => const SizedBox(height: 8),
              itemBuilder: (_, i) {
                final s = visible[i];
                if (_selecting) {
                  return _SessionCard(
                    session: s,
                    selecting: true,
                    selected: _selected.contains(s.id),
                    onTap: () => _toggleSelected(s.id),
                    onLongPress: () => _toggleSelected(s.id),
                    onMore: () => _toggleSelected(s.id),
                  );
                }
                return _SessionCard(
                  session: s,
                  onTap: () {
                    ref.read(recentsProvider.notifier).markOpened(s.id);
                    context.push('/session/${s.id}');
                  },
                  onLongPress: () => _onAction(s),
                  onMore: () => _onAction(s),
                );
              },
            );
          },
          loading: () => const Center(child: CircularProgressIndicator()),
          error: (e, _) => _ErrorView(
            error: e,
            onRetry: () => ref.invalidate(sessionsListProvider),
          ),
        ),
      ),
      // Hidden while selecting: spawning mid-batch would reshuffle the
      // list under the operator's fingers.
      floatingActionButton: _selecting
          ? null
          : FloatingActionButton.extended(
              heroTag: 'sessions_fab',
              onPressed: _onSpawn,
              icon: const Icon(Icons.add),
              label: Text(t.sessions.spawn),
            ),
    );
  }
}

enum _Filter {
  all,
  running,
  idle,
  ended;

  String label() => switch (this) {
        _Filter.all => t.sessions.filters.all,
        _Filter.running => t.sessions.filters.running,
        _Filter.idle => t.sessions.filters.idle,
        _Filter.ended => t.sessions.filters.ended,
      };

  bool matches(SessionSummary s) => switch (this) {
        _Filter.all => true,
        _Filter.running =>
          s.state == SessionState.running || s.state == SessionState.pending,
        _Filter.idle => s.state == SessionState.idle,
        _Filter.ended =>
          s.state == SessionState.stopped || s.state == SessionState.ended,
      };
}

class _FilterBar extends StatelessWidget {
  const _FilterBar({required this.value, required this.onChanged});
  final _Filter value;
  final ValueChanged<_Filter> onChanged;

  @override
  Widget build(BuildContext context) {
    return SizedBox(
      height: 48,
      child: ListView.separated(
        scrollDirection: Axis.horizontal,
        padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 8),
        itemCount: _Filter.values.length,
        separatorBuilder: (_, __) => const SizedBox(width: 8),
        itemBuilder: (_, i) {
          final f = _Filter.values[i];
          final selected = f == value;
          return ChoiceChip(
            label: Text(f.label()),
            selected: selected,
            onSelected: (_) => onChanged(f),
          );
        },
      ),
    );
  }
}

class _SessionCard extends StatelessWidget {
  const _SessionCard({
    required this.session,
    required this.onTap,
    required this.onLongPress,
    required this.onMore,
    this.selecting = false,
    this.selected = false,
  });

  final SessionSummary session;
  final VoidCallback onTap;
  final VoidCallback onLongPress;
  final VoidCallback onMore;

  /// Bulk-selection mode: the trailing "…" becomes a checkbox and the
  /// whole card toggles membership instead of navigating.
  final bool selecting;
  final bool selected;

  @override
  Widget build(BuildContext context) {
    final visual = providerVisualFor(session.providerId);
    return Card(
      shape: selecting && selected
          ? RoundedRectangleBorder(
              borderRadius: BorderRadius.circular(12),
              side: BorderSide(
                color: Theme.of(context).colorScheme.primary,
              ),
            )
          : null,
      child: InkWell(
        onTap: onTap,
        onLongPress: onLongPress,
        borderRadius: BorderRadius.circular(12),
        child: Padding(
          padding: const EdgeInsets.fromLTRB(12, 12, 6, 12),
          child: Row(
            crossAxisAlignment: CrossAxisAlignment.center,
            children: [
              BrandAvatar(providerId: session.providerId, size: 40),
              const SizedBox(width: 12),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Row(
                      children: [
                        Expanded(
                          child: Text(
                            _projectTitle(session),
                            style: Theme.of(context)
                                .textTheme
                                .titleSmall
                                ?.copyWith(fontWeight: FontWeight.w600),
                            overflow: TextOverflow.ellipsis,
                          ),
                        ),
                        const SizedBox(width: 8),
                        _StateBadge(state: session.state),
                      ],
                    ),
                    const SizedBox(height: 6),
                    Row(
                      children: [
                        Flexible(
                          child: Text(
                            _shortCwd(session.cwd),
                            style:
                                Theme.of(context).textTheme.bodySmall?.copyWith(
                                      fontFamily: 'monospace',
                                      fontSize: 11,
                                    ),
                            overflow: TextOverflow.ellipsis,
                          ),
                        ),
                        if (session.worktreeBranch != null) ...[
                          const SizedBox(width: 6),
                          _WorktreeBadge(branch: session.worktreeBranch!),
                        ],
                      ],
                    ),
                    const SizedBox(height: 2),
                    Text(
                      t.sessions.card.startedRelative(
                        provider: visual.label,
                        when: _formatRelative(session.startedAt),
                      ),
                      style: Theme.of(context).textTheme.bodySmall,
                      overflow: TextOverflow.ellipsis,
                    ),
                  ],
                ),
              ),
              if (selecting)
                Checkbox(
                  value: selected,
                  onChanged: (_) => onMore(),
                )
              else
                IconButton(
                  icon: const Icon(Icons.more_vert),
                  tooltip: t.sessions.actions,
                  onPressed: onMore,
                ),
            ],
          ),
        ),
      ),
    );
  }
}

// Marks a worktree-isolated session: branch icon + the session part
// of the managed branch name (opendray/<id> → <id>).
class _WorktreeBadge extends StatelessWidget {
  const _WorktreeBadge({required this.branch});
  final String branch;

  @override
  Widget build(BuildContext context) {
    final short = branch.startsWith('opendray/')
        ? branch.substring('opendray/'.length)
        : branch;
    final color = Theme.of(context).colorScheme.onSurfaceVariant;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
      decoration: BoxDecoration(
        border: Border.all(color: Theme.of(context).dividerColor),
        borderRadius: BorderRadius.circular(4),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(Icons.alt_route, size: 10, color: color),
          const SizedBox(width: 3),
          Text(
            short,
            style: TextStyle(
              fontFamily: 'monospace',
              fontSize: 10,
              color: color,
            ),
          ),
        ],
      ),
    );
  }
}

class _StateBadge extends StatelessWidget {
  const _StateBadge({required this.state});
  final SessionState state;

  @override
  Widget build(BuildContext context) {
    final (bg, fg) = switch (state) {
      SessionState.running => (Colors.green.shade900, Colors.greenAccent),
      SessionState.idle => (Colors.amber.shade900, Colors.amberAccent),
      SessionState.pending => (Colors.grey.shade800, Colors.grey.shade300),
      SessionState.stopped ||
      SessionState.ended =>
        (Colors.grey.shade800, Colors.grey.shade400),
      SessionState.unknown => (Colors.grey.shade800, Colors.grey.shade400),
    };
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 3),
      decoration: BoxDecoration(
        color: bg.withValues(alpha: 0.45),
        border: Border.all(color: fg.withValues(alpha: 0.4)),
        borderRadius: BorderRadius.circular(999),
      ),
      child: Text(
        state.wire,
        style: TextStyle(
          color: fg,
          fontSize: 10,
          fontWeight: FontWeight.w600,
          letterSpacing: 0.5,
        ),
      ),
    );
  }
}

class _EmptyState extends StatelessWidget {
  const _EmptyState({required this.hasAny, required this.filter});
  final bool hasAny;
  final _Filter filter;

  @override
  Widget build(BuildContext context) {
    final muted = Theme.of(context).colorScheme.onSurface.withValues(alpha: 0.3);
    return ListView(
      padding: const EdgeInsets.fromLTRB(24, 80, 24, 24),
      children: [
        Icon(Icons.terminal_outlined, size: 64, color: muted),
        const SizedBox(height: 16),
        Center(
          child: Text(
            hasAny
                ? t.sessions.empty.titleFiltered(filter: filter.label())
                : t.sessions.empty.titleAll,
            style: Theme.of(context).textTheme.titleMedium,
          ),
        ),
        const SizedBox(height: 4),
        Center(
          child: Text(
            hasAny
                ? t.sessions.empty.subtitleFiltered
                : t.sessions.empty.subtitleAll,
            textAlign: TextAlign.center,
            style: Theme.of(context).textTheme.bodySmall,
          ),
        ),
      ],
    );
  }
}

class _ErrorView extends StatelessWidget {
  const _ErrorView({required this.error, required this.onRetry});
  final Object error;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    return ListView(
      padding: const EdgeInsets.fromLTRB(24, 80, 24, 24),
      children: [
        Icon(
          Icons.error_outline,
          size: 48,
          color: Theme.of(context).colorScheme.error,
        ),
        const SizedBox(height: 12),
        Center(
          child: Text(
            t.sessions.errorTitle,
            style: Theme.of(context).textTheme.titleMedium,
          ),
        ),
        const SizedBox(height: 8),
        Center(
          child: Text(
            error.toString(),
            textAlign: TextAlign.center,
            style: Theme.of(context).textTheme.bodySmall,
          ),
        ),
        const SizedBox(height: 16),
        Center(
          child: FilledButton(onPressed: onRetry, child: Text(t.common.retry)),
        ),
      ],
    );
  }
}

String _formatRelative(DateTime ts) {
  final diff = DateTime.now().toUtc().difference(ts.toUtc());
  if (diff.inSeconds < 60) return t.sessions.relative.secondsAgo(n: diff.inSeconds);
  if (diff.inMinutes < 60) return t.sessions.relative.minutesAgo(n: diff.inMinutes);
  if (diff.inHours < 24) return t.sessions.relative.hoursAgo(n: diff.inHours);
  if (diff.inDays < 7) return t.sessions.relative.daysAgo(n: diff.inDays);
  return DateFormat.yMMMd().format(ts.toLocal());
}

// Headline shown on the session card. Prefer the operator-given
// session name, then the cwd's basename (so a session in
// `.../Claude_Workspace/opendray-v2` reads as `opendray-v2` at a
// glance), and only fall back to the opaque `ses_…` id when both
// are missing.
String _projectTitle(SessionSummary session) {
  final name = session.name;
  if (name != null && name.isNotEmpty) return name;
  final base = p.basename(session.cwd);
  if (base.isNotEmpty && base != '/') return base;
  return session.id;
}

// Compact a long cwd to head-ellipsis + last two segments, e.g.
// `/Users/alice/Documents/work/projects/my-app`
// → `…/projects/my-app`. Short paths pass through.
// Keeps the project-identifying tail visible inside the card's
// fixed width.
String _shortCwd(String cwd) {
  if (cwd.isEmpty) return '';
  final parts = p.split(cwd).where((s) => s.isNotEmpty).toList();
  if (parts.length <= 2) return cwd;
  return '…/${parts[parts.length - 2]}/${parts.last}';
}
