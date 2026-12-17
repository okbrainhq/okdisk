#import "MenuController.h"

@implementation ODMenuController {
    NSString *_name;
    ODConfig *_config;
    NSString *_startupError;
    NSString *_preferenceError;
    NSString *_transientError;
    ODBackend _pendingBackend;
    BOOL _reportSwitchStartFailure;
    BOOL _terminationNotified;
}

- (NSMenuItem *)addItemWithTitle:(NSString *)title action:(SEL)action toMenu:(NSMenu *)menu {
    NSMenuItem *item = [menu addItemWithTitle:title action:action keyEquivalent:@""];
    item.target = self;
    return item;
}

- (instancetype)initWithName:(NSString *)name
                   openTitle:(NSString *)openTitle
                      config:(ODConfig *)config
                 configError:(NSString *)configError
                  startGrace:(NSTimeInterval)startGrace
                   stopGrace:(NSTimeInterval)stopGrace {
    if ((self = [super init])) {
        _name = [name copy];
        _config = config;

        _menu = [[NSMenu alloc] initWithTitle:name];
        _menu.autoenablesItems = NO;
        _statusItem = [self addItemWithTitle:@"Stopped" action:NULL toMenu:_menu];
        _statusItem.enabled = NO;
        [_menu addItem:NSMenuItem.separatorItem];
        _startItem = [self addItemWithTitle:@"Start" action:@selector(startAction:) toMenu:_menu];
        _stopItem = [self addItemWithTitle:@"Stop" action:@selector(stopAction:) toMenu:_menu];
        _openItem = [self addItemWithTitle:openTitle action:@selector(openUIAction:) toMenu:_menu];

        _backendMenuItem = [self addItemWithTitle:@"Backend" action:NULL toMenu:_menu];
        NSMenu *backendSubmenu = [[NSMenu alloc] initWithTitle:@"Backend"];
        backendSubmenu.autoenablesItems = NO;
        _goBackendItem = [self addItemWithTitle:ODBackendMenuTitle(ODBackendGo)
                                         action:@selector(selectGoBackend:)
                                         toMenu:backendSubmenu];
        _cBackendItem = [self addItemWithTitle:ODBackendMenuTitle(ODBackendC)
                                        action:@selector(selectCBackend:)
                                        toMenu:backendSubmenu];
        _backendMenuItem.submenu = backendSubmenu;

        _logItem = [self addItemWithTitle:@"Show Service Log" action:@selector(showLogAction:) toMenu:_menu];
        [_menu addItem:NSMenuItem.separatorItem];
        _quitItem = [self addItemWithTitle:[@"Quit " stringByAppendingString:name]
                                    action:@selector(quitAction:)
                                    toMenu:_menu];

        if (!config) {
            _startupError = [configError copy] ?: @"Invalid Server configuration";
            _lastError = _startupError;
        } else {
            _activeBackend = config.defaultBackend;
            ODBackend persisted = config.defaultBackend;
            BOOL found = NO;
            NSString *loadError = nil;
            if (!ODLoadPersistedBackend(config.root, &persisted, &found, &loadError)) {
                _preferenceError = [loadError copy];
                _lastError = _preferenceError;
            } else if (found && [config supportsBackend:persisted]) {
                _activeBackend = persisted;
            }
            NSArray<NSString *> *cmd = [config commandForBackend:_activeBackend];
            _launcher = [[ODLauncher alloc] initWithRoot:config.root
                                                    port:config.port
                                                 command:cmd
                                              startGrace:startGrace
                                               stopGrace:stopGrace];
            __weak ODMenuController *weakSelf = self;
            _launcher.changed = ^{ [weakSelf launcherDidChange]; };
        }
        [self refresh];
    }
    return self;
}

- (void)reportErrorWithTitle:(NSString *)title message:(NSString *)message {
    if (!message.length) return;
    _lastError = [message copy];
    NSLog(@"%@: %@: %@", _name, title, message);
    if (!_quitting && self.presentError) {
        self.presentError(title, message);
    }
}

- (void)startIfReady {
    if (_startupError) {
        [self refresh];
        [self reportErrorWithTitle:@"Cannot Start Server" message:_startupError];
        return;
    }
    if (_preferenceError) {
        [self refresh];
        [self reportErrorWithTitle:@"Cannot Load Backend Preference" message:_preferenceError];
        return;
    }
    if (_launcher && !_quitting) {
        [_launcher start];
    }
}

- (NSString *)statusDisplayText {
    if (_startupError) return _startupError;
    if (_preferenceError) return _preferenceError;
    if (_transientError) return _transientError;
    if (_switching) {
        return [NSString stringWithFormat:@"Switching to %@…", ODBackendShortName(_pendingBackend)];
    }
    NSString *detail = _launcher.detail ?: @"Stopped";
    return [NSString stringWithFormat:@"%@ (%@)", detail, ODBackendShortName(_activeBackend)];
}

- (void)refresh {
    NSString *statusText = [self statusDisplayText];
    _statusItem.title = statusText;
    if (self.onDetailChanged) {
        self.onDetailChanged(statusText);
    }

    BOOL usable = (_config != nil && _launcher != nil);
    BOOL busy = _quitting || _switching || _confirmingSwitch;
    ODPhase phase = _launcher ? _launcher.phase : ODFailed;

    _startItem.enabled = usable && !busy && !_preferenceError && (phase == ODStopped || phase == ODFailed);
    _stopItem.enabled = usable && !busy && (phase == ODReady || phase == ODStarting);
    _openItem.enabled = usable && !busy && phase == ODReady;
    _logItem.enabled = _launcher != nil && [NSFileManager.defaultManager fileExistsAtPath:_launcher.logURL.path];

    BOOL canPickBackend = usable && !busy && phase != ODStopping;
    _backendMenuItem.enabled = canPickBackend;
    _goBackendItem.enabled = canPickBackend && [_config supportsBackend:ODBackendGo];
    _cBackendItem.enabled = canPickBackend && [_config supportsBackend:ODBackendC];

    BOOL showCheckmark = usable && !_preferenceError;
    _goBackendItem.state = (showCheckmark && _activeBackend == ODBackendGo) ? NSControlStateValueOn : NSControlStateValueOff;
    _cBackendItem.state = (showCheckmark && _activeBackend == ODBackendC) ? NSControlStateValueOn : NSControlStateValueOff;

    if (_quitting && (!_launcher || _launcher.pid == 0) && !_terminationNotified) {
        _terminationNotified = YES;
        if (self.readyToTerminate) {
            self.readyToTerminate();
        }
    }
}

- (void)completePendingSwitch {
    ODBackend target = _pendingBackend;
    _switching = NO;

    if (_quitting) {
        [self refresh];
        return;
    }

    if (_launcher.phase != ODStopped) {
        NSString *detail = _launcher.detail ?: @"Previous daemon did not stop cleanly";
        NSString *msg = [NSString stringWithFormat:@"Switch to %@ aborted: %@", ODBackendShortName(target), detail];
        _transientError = msg;
        [self refresh];
        [self reportErrorWithTitle:@"Backend Switch Failed" message:msg];
        return;
    }

    NSString *saveError = nil;
    if (!ODSavePersistedBackend(_config.root, target, &saveError)) {
        _transientError = saveError;
        [self refresh];
        [self reportErrorWithTitle:@"Cannot Save Backend Preference" message:saveError];
        return;
    }

    _preferenceError = nil;
    _transientError = nil;
    _activeBackend = target;
    NSArray<NSString *> *command = [_config commandForBackend:target];
    if (![_launcher setCommand:command]) {
        NSString *msg = @"Cannot switch backend while another process is active";
        _transientError = msg;
        [self refresh];
        [self reportErrorWithTitle:@"Backend Switch Failed" message:msg];
        return;
    }
    _reportSwitchStartFailure = YES;
    [_launcher start];
}

- (void)launcherDidChange {
    if (_switching && _launcher.pid == 0) {
        [self completePendingSwitch];
        return;
    }
    if (_launcher.phase == ODReady) {
        _reportSwitchStartFailure = NO;
        _transientError = nil;
    } else if (_reportSwitchStartFailure && _launcher.phase == ODFailed && _launcher.pid == 0) {
        _reportSwitchStartFailure = NO;
        NSString *detail = _launcher.detail ?: @"Failed to start selected backend";
        [self refresh];
        [self reportErrorWithTitle:@"Backend Switch Failed" message:detail];
        return;
    }
    [self refresh];
}

- (void)startAction:(id)sender {
    (void)sender;
    if (!_launcher || _quitting || _switching || _confirmingSwitch || _preferenceError) return;
    _transientError = nil;
    _reportSwitchStartFailure = NO;
    [_launcher start];
}

- (void)stopAction:(id)sender {
    (void)sender;
    if (!_launcher || _quitting || _switching || _confirmingSwitch) return;
    _transientError = nil;
    _reportSwitchStartFailure = NO;
    [_launcher stop];
}

- (void)openUIAction:(id)sender {
    (void)sender;
    if (!_launcher || _quitting || _switching || _confirmingSwitch) return;
    NSURL *url = [_launcher browserURL];
    if (url && self.openURL) {
        self.openURL(url);
    }
}

- (void)showLogAction:(id)sender {
    (void)sender;
    if (!_launcher || !self.revealLog) return;
    self.revealLog(_launcher.logURL);
}

- (void)selectGoBackend:(id)sender {
    (void)sender;
    [self selectBackend:ODBackendGo];
}

- (void)selectCBackend:(id)sender {
    (void)sender;
    [self selectBackend:ODBackendC];
}

- (void)applyStoppedSwitchTo:(ODBackend)target {
    NSString *saveError = nil;
    if (!ODSavePersistedBackend(_config.root, target, &saveError)) {
        _transientError = saveError;
        [self refresh];
        [self reportErrorWithTitle:@"Cannot Save Backend Preference" message:saveError];
        return;
    }
    _preferenceError = nil;
    _transientError = nil;
    _activeBackend = target;
    [_launcher setCommand:[_config commandForBackend:target]];
    [_launcher resetStoppedState];
    [self refresh];
}

- (void)selectBackend:(ODBackend)target {
    if (!_config || !_launcher || _quitting || _switching || _confirmingSwitch) return;
    if (![_config supportsBackend:target]) return;
    if (_launcher.phase == ODStopping) return;
    if (target == _activeBackend && !_preferenceError) return;

    if (_launcher.pid == 0) {
        [self applyStoppedSwitchTo:target];
        return;
    }

    _confirmingSwitch = YES;
    [self refresh];
    BOOL confirmed = self.confirmRestart ? self.confirmRestart(_activeBackend, target) : YES;
    _confirmingSwitch = NO;

    if (!confirmed || _quitting) {
        [self refresh];
        return;
    }

    NSString *checkError = nil;
    if (!ODCheckBackendPersistenceWritable(_config.root, &checkError)) {
        _transientError = checkError;
        [self refresh];
        [self reportErrorWithTitle:@"Cannot Save Backend Preference" message:checkError];
        return;
    }

    if (_launcher.pid == 0) {
        if (_launcher.phase == ODFailed) {
            NSString *detail = _launcher.detail ?: @"Running service exited unexpectedly";
            [self refresh];
            [self reportErrorWithTitle:@"Backend Switch Failed" message:detail];
        } else {
            [self applyStoppedSwitchTo:target];
        }
        return;
    }
    if (_launcher.phase == ODStopping) {
        [self refresh];
        return;
    }

    _transientError = nil;
    _switching = YES;
    _pendingBackend = target;
    [_launcher stop];
    [self refresh];
}

- (void)quitAction:(id)sender {
    if (self.requestQuit) {
        self.requestQuit(sender);
    }
}

- (BOOL)beginTermination {
    _quitting = YES;
    _switching = NO;
    _reportSwitchStartFailure = NO;
    if (!_launcher || _launcher.pid == 0) {
        [self refresh];
        return YES;
    }
    [_launcher stop];
    [self refresh];
    return NO;
}
@end
