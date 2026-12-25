// Added in this fork of Gopeed (25 December 2026).

import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../api/model/after_status.dart';
import '../../../core/capabilities/app_capabilities.dart';

/// The sleep or shut down switch. The engine holds it and does the counting;
/// the task list's refresh keeps this copy up to date.
final afterDownloadsProvider = NotifierProvider<AfterDownloadsController, AfterStatus>(AfterDownloadsController.new);

class AfterDownloadsController extends Notifier<AfterStatus> {
  @override
  AfterStatus build() => const AfterStatus();

  /// Turns the switch to [action]; an empty string turns it off.
  Future<void> set(String action) async {
    state = AfterStatus.fromJson(await ref.read(gopeedServiceProvider).setAfter(action));
  }

  Future<void> refresh() async {
    state = AfterStatus.fromJson(await ref.read(gopeedServiceProvider).getAfter());
  }
}
