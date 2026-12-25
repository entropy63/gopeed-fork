// Added in this fork of Gopeed (25 December 2026).

import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:shadcn_flutter/shadcn_flutter.dart' hide Column, Expanded, Row;
import 'package:window_manager/window_manager.dart';

import '../../../../api/model/after_status.dart';
import '../../../../core/window/app_window_chrome.dart';
import '../../../../l10n/l10n.dart';
import '../../../../shared/theme/app_design_tokens.dart';
import '../../../../shared/theme/app_palette.dart';
import '../../application/after_downloads_controller.dart';

/// The sidebar switch: sleep or shut down when all downloads finish.
/// Tapping the chosen one again turns it off.
class AfterDownloadsCard extends ConsumerWidget {
  const AfterDownloadsCard({super.key});

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final status = ref.watch(afterDownloadsProvider);
    if (!status.supported) return const SizedBox.shrink();
    final palette = AppPalette.of(context);

    // One button above the other: the sidebar is narrow and some languages are long.
    Widget choice(String action, String label, String key) {
      final selected = status.action == action;
      void tap() => unawaited(ref.read(afterDownloadsProvider.notifier).set(selected ? '' : action));
      final text = Text(label, textAlign: TextAlign.center);
      return selected
          ? PrimaryButton(key: ValueKey(key), alignment: Alignment.center, onPressed: tap, child: text)
          : OutlineButton(key: ValueKey(key), alignment: Alignment.center, onPressed: tap, child: text);
    }

    final note = status.error.isNotEmpty
        ? context.l10n.afterFailed(status.error)
        : status.action.isEmpty
        ? null
        : status.paused > 0
        ? context.l10n.afterPaused(status.paused)
        : context.l10n.afterWaiting;

    return Container(
      margin: const EdgeInsets.symmetric(horizontal: 8),
      padding: const EdgeInsets.all(AppDesignTokens.space8),
      decoration: BoxDecoration(
        color: palette.cardBg,
        borderRadius: BorderRadius.circular(AppDesignTokens.controlRadius),
        border: Border.all(color: palette.border),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Text(context.l10n.afterTitle, style: TextStyle(color: palette.textSecondary, fontSize: 11)),
          const SizedBox(height: AppDesignTokens.space8),
          choice(AfterStatus.sleep, context.l10n.afterSleep, 'after-sleep'),
          const SizedBox(height: AppDesignTokens.space4),
          choice(AfterStatus.shutdown, context.l10n.afterShutDown, 'after-shutdown'),
          if (note != null) ...[
            const SizedBox(height: AppDesignTokens.space8),
            Text(
              note,
              key: const ValueKey('after-note'),
              style: TextStyle(color: status.error.isNotEmpty ? palette.error : palette.textMuted, fontSize: 11),
            ),
          ],
        ],
      ),
    );
  }
}

/// Covers the window during the countdown, and brings the window to the front
/// so that it can be seen and cancelled.
class AfterDownloadsCountdown extends ConsumerStatefulWidget {
  const AfterDownloadsCountdown({super.key});

  @override
  ConsumerState<AfterDownloadsCountdown> createState() => _AfterDownloadsCountdownState();
}

class _AfterDownloadsCountdownState extends ConsumerState<AfterDownloadsCountdown> {
  Future<void> _window(bool counting) async {
    if (!AppWindowChrome.isDesktopWindow) return;
    try {
      if (counting) {
        if (await windowManager.isMinimized()) await windowManager.restore();
        await windowManager.setAlwaysOnTop(true);
        await windowManager.show();
        await windowManager.focus();
      } else {
        await windowManager.setAlwaysOnTop(false);
      }
    } catch (_) {
      // The countdown still shows in the window wherever it is.
    }
  }

  @override
  Widget build(BuildContext context) {
    ref.listen(afterDownloadsProvider.select((status) => status.counting), (_, counting) {
      unawaited(_window(counting));
    });
    final status = ref.watch(afterDownloadsProvider);
    if (!status.counting) return const SizedBox.shrink();
    final palette = AppPalette.of(context);
    final message = status.action == AfterStatus.sleep
        ? context.l10n.afterSleepCountdown(status.secondsLeft)
        : context.l10n.afterShutDownCountdown(status.secondsLeft);

    return ColoredBox(
      key: const ValueKey('after-countdown'),
      color: palette.bg.withValues(alpha: 0.85),
      child: Center(
        child: SingleChildScrollView(
          padding: const EdgeInsets.all(AppDesignTokens.space16),
          child: Container(
            constraints: const BoxConstraints(maxWidth: 380),
            padding: const EdgeInsets.all(AppDesignTokens.space24),
            decoration: BoxDecoration(
              color: palette.cardBg,
              borderRadius: BorderRadius.circular(12),
              border: Border.all(color: palette.border),
            ),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Text(
                  context.l10n.afterCountdownTitle,
                  textAlign: TextAlign.center,
                  style: TextStyle(color: palette.textPrimary, fontSize: 18, fontWeight: FontWeight.w700),
                ),
                const SizedBox(height: AppDesignTokens.space12),
                Text(
                  message,
                  textAlign: TextAlign.center,
                  style: TextStyle(color: palette.textSecondary),
                ),
                const SizedBox(height: AppDesignTokens.space24),
                PrimaryButton(
                  key: const ValueKey('after-cancel'),
                  alignment: Alignment.center,
                  onPressed: () => unawaited(ref.read(afterDownloadsProvider.notifier).set('')),
                  child: Text(context.l10n.cancel),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}
