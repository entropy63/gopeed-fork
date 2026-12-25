// Added in this fork of Gopeed (25 December 2026).

import 'package:flutter/widgets.dart';
import 'package:shadcn_flutter/shadcn_flutter.dart' hide Column, Expanded, Row;

import '../../../../l10n/l10n.dart';
import '../../../../shared/theme/app_design_tokens.dart';
import '../../../../shared/theme/app_palette.dart';
import '../../../../shared/widgets/app_text_field.dart';

/// Asks for an archive password. Returns null when cancelled.
Future<String?> showUnpackPasswordDialog(BuildContext context, {required bool wrong}) {
  final controller = TextEditingController();
  final dialog = const DialogOverlayHandler().show<String?>(
    context: context,
    alignment: Alignment.center,
    builder: (dialogContext) {
      final palette = AppPalette.of(dialogContext);
      final width = (MediaQuery.sizeOf(dialogContext).width - 128).clamp(180.0, 380.0);
      void submit() {
        if (controller.text.isNotEmpty) closeOverlay(dialogContext, controller.text);
      }

      return AlertDialog(
        title: Text(dialogContext.l10n.unpackPasswordTitle),
        content: SizedBox(
          width: width,
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              if (wrong) ...[
                Text(dialogContext.l10n.unpackWrongPassword, style: TextStyle(color: palette.error)),
                const SizedBox(height: AppDesignTokens.space12),
              ],
              AppTextField(
                key: const ValueKey('unpack-password-field'),
                controller: controller,
                obscureText: true,
                autofocus: true,
                onSubmitted: (_) => submit(),
              ),
            ],
          ),
        ),
        actions: [
          SecondaryButton(onPressed: () => closeOverlay(dialogContext), child: Text(dialogContext.l10n.cancel)),
          PrimaryButton(
            key: const ValueKey('unpack-password-confirm'),
            onPressed: submit,
            child: Text(dialogContext.l10n.unpack),
          ),
        ],
      );
    },
  );
  return dialog.future;
}
