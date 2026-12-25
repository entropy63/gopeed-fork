// Added in this fork of Gopeed (25 December 2026).

/// What the engine will do with the PC once all downloads are finished.
class AfterStatus {
  const AfterStatus({
    this.supported = false,
    this.action = '',
    this.phase = 'off',
    this.secondsLeft = 0,
    this.paused = 0,
    this.error = '',
  });

  factory AfterStatus.fromJson(Map<String, dynamic> json) => AfterStatus(
    supported: json['supported'] as bool? ?? false,
    action: json['action'] as String? ?? '',
    phase: json['phase'] as String? ?? 'off',
    secondsLeft: (json['secondsLeft'] as num?)?.toInt() ?? 0,
    paused: (json['paused'] as num?)?.toInt() ?? 0,
    error: json['error'] as String? ?? '',
  );

  static const sleep = 'sleep';
  static const shutdown = 'shutdown';

  /// False where the engine can't sleep or shut down the machine.
  final bool supported;

  /// [sleep], [shutdown], or empty when the switch is off.
  final String action;

  /// `off`, `waiting` or `counting`.
  final String phase;
  final int secondsLeft;

  /// Paused downloads that are holding the action up.
  final int paused;

  /// Why the last attempt failed.
  final String error;

  bool get counting => phase == 'counting';

  Map<String, dynamic> toJson() => {
    'supported': supported,
    'action': action,
    'phase': phase,
    'secondsLeft': secondsLeft,
    'paused': paused,
    'error': error,
  };

  @override
  bool operator ==(Object other) =>
      other is AfterStatus &&
      other.supported == supported &&
      other.action == action &&
      other.phase == phase &&
      other.secondsLeft == secondsLeft &&
      other.paused == paused &&
      other.error == error;

  @override
  int get hashCode => Object.hash(supported, action, phase, secondsLeft, paused, error);
}
