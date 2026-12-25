// Added in this fork of Gopeed (25 December 2026).

import 'package:flutter/widgets.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:gopeed/api/model/task.dart' as api;
import 'package:gopeed/core/capabilities/app_capabilities.dart';
import 'package:gopeed/core/capabilities/capability_rpc.dart';
import 'package:gopeed/core/capabilities/gopeed_capability.dart';
import 'package:gopeed/features/tasks/application/after_downloads_controller.dart';
import 'package:gopeed/features/tasks/application/tasks_controller.dart';
import 'package:gopeed/features/tasks/presentation/widgets/after_downloads.dart';
import 'package:gopeed/l10n/l10n.dart';
import 'package:gopeed/shared/theme/app_theme.dart';
import 'package:shadcn_flutter/shadcn_flutter.dart' as shad;

/// Stands in for the engine's switch. Nothing here can sleep or shut down.
class _Engine {
  bool supported = true;
  String action = '';
  String phase = 'off';
  int secondsLeft = 0;
  int paused = 0;
  String error = '';
  bool broken = false;
  final sent = <String>[];

  Map<String, dynamic> get status => {
    'supported': supported,
    'action': action,
    'phase': phase,
    'secondsLeft': secondsLeft,
    'paused': paused,
    if (error.isNotEmpty) 'error': error,
  };

  CapabilityRegistry registry() => CapabilityRegistry(createAppCapabilityCodecs())
    ..bind(GopeedMethods.getTasks, (_) => <api.Task>[])
    ..bind(GopeedMethods.getAfter, (_) => broken ? throw StateError('no engine') : status)
    ..bind(GopeedMethods.setAfter, (value) {
      sent.add(value);
      action = value;
      phase = value.isEmpty ? 'off' : 'waiting';
      return status;
    });
}

Future<ProviderContainer> _pump(WidgetTester tester, _Engine engine) async {
  final container = ProviderContainer(
    overrides: [appCapabilitiesProvider.overrideWithValue(AppCapabilities(LocalCapabilityInvoker(engine.registry())))],
  );
  addTearDown(container.dispose);
  await tester.pumpWidget(
    UncontrolledProviderScope(
      container: container,
      child: shad.ShadcnApp(
        theme: AppTheme.light(),
        materialTheme: AppTheme.materialLight(),
        localizationsDelegates: AppLocalizations.localizationsDelegates,
        supportedLocales: AppLocalizations.supportedLocales,
        home: const Stack(
          fit: StackFit.expand,
          children: [
            Align(
              alignment: Alignment.bottomLeft,
              child: SizedBox(width: 192, child: AfterDownloadsCard()),
            ),
            AfterDownloadsCountdown(),
          ],
        ),
      ),
    ),
  );
  await container.read(afterDownloadsProvider.notifier).refresh();
  await tester.pumpAndSettle();
  return container;
}

const _sleep = ValueKey('after-sleep');
const _shutDown = ValueKey('after-shutdown');
const _countdown = ValueKey('after-countdown');

String _note(WidgetTester tester) => tester.widget<Text>(find.byKey(const ValueKey('after-note'))).data!;

void main() {
  testWidgets('there is no switch where the PC cannot be put to sleep', (tester) async {
    await _pump(tester, _Engine()..supported = false);
    expect(find.byKey(_sleep), findsNothing);
    expect(find.byKey(_shutDown), findsNothing);
  });

  testWidgets('choosing turns the switch on and choosing again turns it off', (tester) async {
    final engine = _Engine();
    await _pump(tester, engine);
    expect(find.byKey(const ValueKey('after-note')), findsNothing);

    await tester.tap(find.byKey(_sleep));
    await tester.pumpAndSettle();
    expect(_note(tester), 'On. Waiting for downloads to finish.');

    await tester.tap(find.byKey(_shutDown));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(_shutDown));
    await tester.pumpAndSettle();
    expect(engine.sent, ['sleep', 'shutdown', '']);
    expect(find.byKey(const ValueKey('after-note')), findsNothing);
  });

  testWidgets('paused downloads and a failure are explained', (tester) async {
    final engine = _Engine()
      ..action = 'sleep'
      ..phase = 'waiting'
      ..paused = 2;
    final container = await _pump(tester, engine);
    expect(_note(tester), '2 paused downloads are holding it up.');

    engine
      ..action = ''
      ..phase = 'off'
      ..paused = 0
      ..error = 'access denied';
    await container.read(afterDownloadsProvider.notifier).refresh();
    await tester.pumpAndSettle();
    expect(_note(tester), 'That did not work: access denied');
  });

  testWidgets('the countdown covers the window and Cancel turns the switch off', (tester) async {
    final engine = _Engine()
      ..action = 'shutdown'
      ..phase = 'counting'
      ..secondsLeft = 42;
    await _pump(tester, engine);
    expect(find.byKey(_countdown), findsOneWidget);
    expect(find.text('The PC will shut down in 42 s.'), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('after-cancel')));
    await tester.pumpAndSettle();
    expect(engine.sent, ['']);
    expect(find.byKey(_countdown), findsNothing);
  });

  test('the list refresh reads the switch, and carries on when it cannot', () async {
    final engine = _Engine()
      ..action = 'sleep'
      ..phase = 'counting'
      ..secondsLeft = 9;
    final container = ProviderContainer(
      overrides: [
        appCapabilitiesProvider.overrideWithValue(AppCapabilities(LocalCapabilityInvoker(engine.registry()))),
      ],
    );
    addTearDown(container.dispose);
    await container.read(tasksControllerProvider.future);
    expect(container.read(afterDownloadsProvider).secondsLeft, 9);

    engine.broken = true;
    await container.read(tasksControllerProvider.notifier).refresh(silent: true);
    expect(container.read(tasksControllerProvider).value?.lastError, isNull);
    expect(container.read(tasksControllerProvider).hasError, isFalse);
  });
}
