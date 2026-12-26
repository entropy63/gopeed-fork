import 'dart:async';

import 'package:flutter/foundation.dart' show kIsWeb;
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:go_router/go_router.dart';
import 'package:gopeed/api/model/create_task.dart';
import 'package:gopeed/api/model/create_task_batch.dart';
import 'package:gopeed/api/model/downloader_config.dart';
import 'package:gopeed/api/model/request.dart';
import 'package:gopeed/api/model/resolve_result.dart';
import 'package:gopeed/api/model/resource.dart';
import 'package:gopeed/app/app.dart';
import 'package:gopeed/app/application/app_deep_link_controller.dart';
import 'package:gopeed/app/application/app_notification_controller.dart';
import 'package:gopeed/app/application/app_platform_controller.dart';
import 'package:gopeed/app/application/app_runtime_controller.dart';
import 'package:gopeed/app/router/app_router.dart';
import 'package:gopeed/core/capabilities/app_capabilities.dart';
import 'package:gopeed/core/capabilities/capability_rpc.dart';
import 'package:gopeed/core/capabilities/gopeed_capability.dart';
import 'package:gopeed/core/capabilities/storage_capability.dart';
import 'package:gopeed/core/common/api_server_state.dart';
import 'package:gopeed/core/common/start_config.dart';
import 'package:gopeed/core/window/window_capability_transport.dart';
import 'package:gopeed/features/home/presentation/pages/home_page.dart';
import 'package:gopeed/features/tasks/application/task_list_navigation.dart';
import 'package:gopeed/features/tasks/application/tasks_controller.dart';
import 'package:gopeed/features/tasks/presentation/pages/create_task_window_page.dart';
import 'package:gopeed/shared/theme/app_design_tokens.dart';
import 'package:gopeed/shared/widgets/app_text_field.dart';

void main() {
  const windowChannel = MethodChannel('mixin.one/desktop_multi_window');
  const channels = MethodChannel('mixin.one/desktop_multi_window/channels');
  const windowManagerChannel = MethodChannel('window_manager');
  final binding = TestWidgetsFlutterBinding.ensureInitialized();
  final messenger = TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

  setUp(() {
    binding.platformDispatcher.localesTestValue = const [Locale('en')];
    messenger.setMockMethodCallHandler(windowChannel, (_) async => throw PlatformException(code: 'unavailable'));
    messenger.setMockMethodCallHandler(channels, (_) async => null);
    messenger.setMockMethodCallHandler(
      windowManagerChannel,
      (call) async => call.method == 'isMinimized' ? false : null,
    );
  });
  tearDown(() async {
    await AppWindowCapabilityHost.instance.stop();
    messenger.setMockMethodCallHandler(windowChannel, null);
    messenger.setMockMethodCallHandler(channels, null);
    messenger.setMockMethodCallHandler(windowManagerChannel, null);
    binding.platformDispatcher.clearLocalesTestValue();
  });

  Future<ProviderContainer> mount(WidgetTester tester, {CapabilityRegistry? registry}) async {
    tester.view.physicalSize = const Size(1024, 768);
    tester.view.devicePixelRatio = 1;
    addTearDown(tester.view.resetPhysicalSize);
    addTearDown(tester.view.resetDevicePixelRatio);
    registry ??= CapabilityRegistry(createAppCapabilityCodecs())
      ..bind(GopeedMethods.getConfig, (_) => DownloaderConfig(downloadDir: '/downloads'));
    final container = ProviderContainer(
      overrides: [
        appCapabilitiesProvider.overrideWithValue(AppCapabilities(LocalCapabilityInvoker(registry))),
        appRuntimeControllerProvider.overrideWith(_Runtime.new),
        appPlatformControllerProvider.overrideWith(_Platform.new),
        appDeepLinkControllerProvider.overrideWith(_DeepLinks.new),
        appNotificationControllerProvider.overrideWith(_Notifications.new),
        tasksControllerProvider.overrideWith(_Tasks.new),
      ],
    );
    addTearDown(container.dispose);
    await tester.pumpWidget(UncontrolledProviderScope(container: container, child: const GopeedApp()));
    await tester.pumpAndSettle();
    return container;
  }

  Future<void> unmount(WidgetTester tester) async {
    await tester.pumpWidget(const SizedBox.shrink());
    await tester.pumpAndSettle();
    expect(tester.takeException(), isNull);
  }

  testWidgets(
    'modal cancel and history restore preserve the mounted task list',
    (tester) async {
      await mount(tester);
      final router = GoRouter.of(AppRouter.rootNavigatorKey.currentContext!);
      final home = tester.state(find.byType(HomePage));
      final search = find.descendant(
        of: find.byKey(const ValueKey('tasks-search-field-container')),
        matching: find.byType(AppTextField),
      );
      await tester.enterText(search, 'keep this filter');
      await tester.pumpAndSettle();
      final before = router.routeInformationProvider.value;
      await tester.tap(find.byKey(const ValueKey('tasks-create-button-container')));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('app-window-modal')), findsOneWidget);
      expect(find.byType(HomePage, skipOffstage: false), findsOneWidget);
      final opened = router.routeInformationProvider.value;
      expect(tester.getSize(find.byType(CreateTaskWindowPage)), AppDesignTokens.createLinkModalSize);
      final padding = tester.widget<Padding>(find.byKey(const ValueKey('create-task-safe-content')));
      expect(padding.padding, EdgeInsets.zero);
      // Not a web link, so nothing is looked up.
      await tester.enterText(find.byKey(const ValueKey('create-task-url-input')), 'ed2k://|file|a.zip|1|0|/');
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('create-task-next-button')));
      await tester.pumpAndSettle();
      expect(tester.getSize(find.byKey(const ValueKey('app-window-modal'))), const Size(820, 620));

      await router.routeInformationProvider.didPushRouteInformation(before);
      await tester.pumpAndSettle();
      expect(find.byType(CreateTaskWindowPage), findsNothing);
      expect(tester.state(find.byType(HomePage)), same(home));
      expect(tester.widget<AppTextField>(search).controller!.text, 'keep this filter');
      await router.routeInformationProvider.didPushRouteInformation(opened);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('app-window-modal')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('create-task-cancel-button')));
      await tester.pumpAndSettle();
      expect(tester.state(find.byType(HomePage)), same(home));
      expect(tester.widget<AppTextField>(search).controller!.text, 'keep this filter');
      await unmount(tester);
    },
    variant: TargetPlatformVariant({TargetPlatform.macOS}),
  );

  testWidgets(
    'native download progress failure leaves the main window in place',
    (tester) async {
      await mount(tester);
      final home = tester.state(find.byType(HomePage));
      final windowCalls = <String>[];
      messenger.setMockMethodCallHandler(windowManagerChannel, (call) async {
        windowCalls.add(call.method);
        return null;
      });
      expect(await AppRouter.openDownloadProgress('missing'), isFalse);
      await tester.pumpAndSettle();
      expect(windowCalls, isEmpty);
      expect(find.byKey(const ValueKey('app-window-modal')), findsNothing);
      expect(tester.state(find.byType(HomePage)), same(home));
      await unmount(tester);
    },
    variant: TargetPlatformVariant({TargetPlatform.macOS}),
  );

  testWidgets('modal fits phone, tablet and desktop viewports', (tester) async {
    await mount(tester);
    final router = GoRouter.of(AppRouter.rootNavigatorKey.currentContext!);
    router.go('/create');
    await tester.pumpAndSettle();
    final next = find.byKey(const ValueKey('create-task-next-button'));
    final confirm = find.byKey(const ValueKey('create-task-confirm-button'));
    // Not a web link, so nothing is looked up.
    await tester.enterText(find.byKey(const ValueKey('create-task-url-input')), 'ed2k://|file|a.zip|1|0|/');
    await tester.pump();
    void expectInside(Size size) {
      final bounds = tester.getRect(find.byKey(const ValueKey('app-window-modal')));
      expect(bounds.left, greaterThan(0));
      expect(bounds.top, greaterThanOrEqualTo(0));
      expect(bounds.right, lessThan(size.width));
      expect(bounds.bottom, lessThanOrEqualTo(size.height));
    }

    for (final size in [const Size(375, 667), const Size(768, 700), const Size(1280, 900)]) {
      tester.view.physicalSize = size;
      await tester.pumpAndSettle();
      expectInside(size);
      expect(next.hitTestable(), findsOneWidget);
      expect(tester.takeException(), isNull);
      await tester.tap(next);
      await tester.pumpAndSettle();
      expectInside(size);
      expect(confirm.hitTestable(), findsOneWidget);
      expect(tester.takeException(), isNull);
      await tester.tap(find.byKey(const ValueKey('create-task-back-button')));
      await tester.pumpAndSettle();
    }
    tester.view.physicalSize = const Size(375, 667);
    tester.view.viewInsets = const FakeViewPadding(bottom: 260);
    addTearDown(tester.view.resetViewInsets);
    await tester.pumpAndSettle();
    // The room above the keyboard is enough for the whole first step.
    expect(tester.getSize(find.byType(CreateTaskWindowPage)).height, AppDesignTokens.createLinkModalSize.height);
    expect(tester.getRect(next).bottom, lessThanOrEqualTo(667 - 260));
    expect(next.hitTestable(), findsOneWidget);
    await tester.tap(next);
    await tester.pumpAndSettle();
    expect(tester.getRect(confirm).bottom, lessThanOrEqualTo(667 - 260));
    expect(confirm.hitTestable(), findsOneWidget);
    // The buttons sit at the bottom of the modal: no room is left for the keyboard twice.
    final modal = tester.getRect(find.byKey(const ValueKey('app-window-modal')));
    expect(modal.bottom - tester.getRect(confirm).bottom, lessThan(30));
    expect(tester.takeException(), isNull);
    tester.view.resetViewInsets();
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('create-task-cancel-button')));
    await tester.pumpAndSettle();
    expect(find.byType(HomePage), findsOneWidget);
    await unmount(tester);
  }, variant: TargetPlatformVariant({TargetPlatform.macOS}));

  testWidgets(
    'failed submission keeps input and retry submits once then selects downloads',
    (tester) async {
      var attempts = 0;
      Completer<CreateTaskBatchResult>? pending;
      final registry = CapabilityRegistry(createAppCapabilityCodecs())
        ..bind(
          GopeedMethods.getConfig,
          (_) => DownloaderConfig(downloadDir: '/downloads')..extra.defaultDirectDownload = true,
        )
        ..bind(StorageMethods.saveCreateHistory, (_) => const RpcUnit())
        ..bind(GopeedMethods.createTaskBatch, (_) {
          attempts++;
          if (attempts == 1) throw StateError('offline');
          pending = Completer<CreateTaskBatchResult>();
          return pending!.future;
        });
      final container = await mount(tester, registry: registry);
      await AppRouter.openCreateTask(
        createTask: CreateTask(req: Request(url: 'https://example.com/file.zip')),
      );
      await tester.pumpAndSettle();
      final url = find.byKey(const ValueKey('create-task-url-input'));
      expect(url, findsNothing);
      final confirm = find.byKey(const ValueKey('create-task-confirm-button'));
      await tester.tap(confirm);
      await tester.pumpAndSettle();
      expect(attempts, 1);
      await tester.pump(const Duration(seconds: 6));
      await tester.pumpAndSettle();
      expect(url, findsNothing);
      expect(find.byKey(const ValueKey('app-window-modal')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('create-task-back-button')));
      await tester.pumpAndSettle();
      expect(tester.widget<AppTextField>(url).controller!.text, 'https://example.com/file.zip');
      await tester.tap(find.byKey(const ValueKey('create-task-next-button')));
      await tester.pumpAndSettle();
      await tester.pump(const Duration(milliseconds: 300));
      await tester.tap(confirm);
      await tester.pump();
      await tester.tap(confirm);
      await tester.pump();
      expect(attempts, 2);
      pending!.complete(CreateTaskBatchResult(taskIds: ['new-task']));
      await tester.pumpAndSettle();
      expect(find.byType(CreateTaskWindowPage), findsNothing);
      expect(container.read(taskListNavigationProvider), 1);
      expect(find.byType(HomePage), findsOneWidget);
      await unmount(tester);
    },
    variant: TargetPlatformVariant({TargetPlatform.macOS}),
  );

  testWidgets(
    'a magnet shows its files in the new-download window and submits them',
    (tester) async {
      CreateTaskBatch? submitted;
      final registry = CapabilityRegistry(createAppCapabilityCodecs())
        ..bind(GopeedMethods.getConfig, (_) => DownloaderConfig(downloadDir: '/downloads'))
        ..bind(StorageMethods.saveCreateHistory, (_) => const RpcUnit())
        ..bind(
          GopeedMethods.resolve,
          (_) => ResolveResult(
            id: 'resolved-torrent',
            res: Resource(
              name: 'bundle',
              files: [
                FileInfo(name: 'first.zip', size: 10),
                FileInfo(name: 'second.zip', size: 20),
              ],
            ),
          ),
        )
        ..bind(GopeedMethods.createTaskBatch, (batch) {
          submitted = batch;
          return CreateTaskBatchResult(taskIds: ['torrent-task']);
        });
      await mount(tester, registry: registry);
      await AppRouter.openCreateTask(
        createTask: CreateTask(req: Request(url: 'magnet:?xt=urn:btih:test')),
      );
      await tester.pumpAndSettle();
      // Modified from Gopeed: the file list is inside the new-download window.
      await tester.pump(const Duration(milliseconds: 500));
      await tester.pumpAndSettle();
      expect(find.text('first.zip'), findsOneWidget);
      expect(find.byKey(const ValueKey('resolve-create-button')), findsNothing);
      expect(submitted, isNull);
      await tester.tap(find.byKey(const ValueKey('create-task-confirm-button')));
      await tester.pumpAndSettle();
      expect(submitted!.reqs!.single.rid, 'resolved-torrent');
      expect(submitted!.reqs!.single.opts!.selectFiles, [0, 1]);
      expect(find.byType(CreateTaskWindowPage), findsNothing);
      expect(find.byType(HomePage), findsOneWidget);
      await unmount(tester);
    },
    variant: TargetPlatformVariant({TargetPlatform.macOS}),
  );

  testWidgets('cancel returns to the section underneath the modal', (tester) async {
    await mount(tester);
    final router = GoRouter.of(AppRouter.rootNavigatorKey.currentContext!);
    router.go('/settings');
    await tester.pumpAndSettle();
    await AppRouter.openCreateTask();
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('app-window-modal')), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('create-task-cancel-button')));
    await tester.pumpAndSettle();
    expect(router.state.uri.path, '/settings');
    await unmount(tester);
  }, variant: TargetPlatformVariant({TargetPlatform.macOS}));

  testWidgets(
    'native mobile opens a page and updates repeated share requests',
    (tester) async {
      await mount(tester);
      await AppRouter.openCreateTask(
        createTask: CreateTask(req: Request(url: 'https://example.com/first.zip')),
      );
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('app-window-modal')), findsNothing);
      expect(find.byType(CreateTaskWindowPage), findsOneWidget);
      await AppRouter.openCreateTask(
        createTask: CreateTask(req: Request(url: 'https://example.com/second.zip')),
      );
      await tester.pumpAndSettle();
      final url = find.byKey(const ValueKey('create-task-url-input'));
      expect(url, findsNothing);
      await tester.tap(find.byKey(const ValueKey('create-task-back-button')));
      await tester.pumpAndSettle();
      expect(tester.widget<AppTextField>(url).controller!.text, 'https://example.com/second.zip');
      await tester.tap(find.byKey(const ValueKey('create-task-cancel-button')));
      await tester.pumpAndSettle();
      expect(find.byType(HomePage), findsOneWidget);
      await unmount(tester);
    },
    skip: kIsWeb,
    variant: TargetPlatformVariant({TargetPlatform.android, TargetPlatform.iOS}),
  );

  testWidgets('logo returns home with mouse and keyboard activation', (tester) async {
    await mount(tester);
    final router = GoRouter.of(AppRouter.rootNavigatorKey.currentContext!);
    final logo = find.byKey(const ValueKey('primary-rail-home-button'));
    for (final keyboard in [false, true]) {
      router.go('/settings');
      await tester.pumpAndSettle();
      if (keyboard) {
        Focus.of(tester.element(find.byKey(const ValueKey('primary-rail-app-mark')))).requestFocus();
        await tester.pump();
        await tester.sendKeyEvent(LogicalKeyboardKey.enter);
      } else {
        await tester.tap(logo);
      }
      await tester.pumpAndSettle();
      expect(router.state.uri.path, '/');
      expect(find.byType(HomePage), findsOneWidget);
    }
    await unmount(tester);
  }, variant: TargetPlatformVariant({TargetPlatform.macOS}));
}

class _Runtime extends AppRuntimeController {
  @override
  Future<AppRuntimeState> build() async => AppRuntimeState(
    startConfig: StartConfig()
      ..network = 'tcp'
      ..address = '127.0.0.1:9999'
      ..apiEnable = true
      ..apiToken = ''
      ..storage = 'bolt'
      ..storageDir = ''
      ..refreshInterval = 0,
    apiServerState: ApiServerState.fromJson({}),
    downloaderConfig: DownloaderConfig()..extra.locale = 'en',
  );
}

class _Platform extends AppPlatformController {
  @override
  Future<AppPlatformState> build() async => const AppPlatformState(started: true);
}

class _DeepLinks extends AppDeepLinkController {
  @override
  Future<AppDeepLinkState> build() async => const AppDeepLinkState(started: true);
}

class _Notifications extends AppNotificationController {
  @override
  Future<AppNotificationState> build() async => const AppNotificationState(started: true);
}

class _Tasks extends TasksController {
  @override
  Future<TasksState> build() async => const TasksState(tasks: []);
}
