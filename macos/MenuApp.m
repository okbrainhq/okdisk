#import <Cocoa/Cocoa.h>
#import "MenuApp.h"
#import "MenuController.h"
#include <signal.h>
#include <sys/stat.h>

static void activateAppForAlert(void) {
#if defined(__MAC_14_0) && __MAC_OS_X_VERSION_MAX_ALLOWED >= 140000
    if (@available(macOS 14.0, *)) {
        [NSApp activate];
        return;
    }
#endif
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
    [NSApp activateIgnoringOtherApps:YES];
#pragma clang diagnostic pop
}

@interface ODMenuApp : NSObject <NSApplicationDelegate>
- (instancetype)initWithName:(NSString *)name openTitle:(NSString *)openTitle makeConfig:(ODConfigFactory)makeConfig glyph:(ODStatusGlyph)glyph;
@end

@implementation ODMenuApp {
    NSString *_name, *_openTitle;
    ODConfigFactory _makeConfig;
    ODStatusGlyph _glyph;
    ODMenuController *_controller;
    NSStatusItem *_item;
    dispatch_source_t _term, _interrupt;
}

- (instancetype)initWithName:(NSString *)name openTitle:(NSString *)openTitle makeConfig:(ODConfigFactory)makeConfig glyph:(ODStatusGlyph)glyph {
    self = [super init];
    if (self) {
        _name = [name copy];
        _openTitle = [openTitle copy];
        _makeConfig = makeConfig;
        _glyph = glyph;
    }
    return self;
}

- (void)applicationDidFinishLaunching:(NSNotification *)note {
    (void)note;
    NSBundle *bundle = NSBundle.mainBundle;
    NSString *error = nil;
    NSArray *args = NSProcessInfo.processInfo.arguments;
    ODConfig *config = _makeConfig(bundle, [args subarrayWithRange:NSMakeRange(1, args.count - 1)], &error);

    _item = [NSStatusBar.systemStatusBar statusItemWithLength:NSSquareStatusItemLength];
    ODConfigureStatusButton(_item.button, _name, _glyph);

    _controller = [[ODMenuController alloc] initWithName:_name
                                               openTitle:_openTitle
                                                  config:config
                                             configError:error
                                              startGrace:20
                                               stopGrace:40];
    __weak ODMenuApp *weakSelf = self;
    _controller.onDetailChanged = ^(NSString *detail) {
        ODMenuApp *strongSelf = weakSelf;
        if (strongSelf) {
            ODSetStatusButtonDetail(strongSelf->_item.button, strongSelf->_name, detail);
        }
    };
    _controller.confirmRestart = ^BOOL(ODBackend fromBackend, ODBackend toBackend) {
        (void)fromBackend;
        NSAlert *alert = [[NSAlert alloc] init];
        alert.alertStyle = NSAlertStyleInformational;
        alert.messageText = [NSString stringWithFormat:@"Switch backend to %@?", ODBackendMenuTitle(toBackend)];
        alert.informativeText = [NSString stringWithFormat:
            @"OKDisk Server is currently running. Switching will gracefully stop the running %@ daemon and restart with %@.",
            ODBackendMenuTitle(fromBackend), ODBackendMenuTitle(toBackend)];
        [alert addButtonWithTitle:@"Restart"];
        [alert addButtonWithTitle:@"Cancel"];
        activateAppForAlert();
        return [alert runModal] == NSAlertFirstButtonReturn;
    };
    _controller.presentError = ^(NSString *title, NSString *message) {
        NSAlert *alert = [[NSAlert alloc] init];
        alert.alertStyle = NSAlertStyleWarning;
        alert.messageText = title;
        alert.informativeText = message;
        [alert addButtonWithTitle:@"OK"];
        activateAppForAlert();
        [alert runModal];
    };
    _controller.openURL = ^(NSURL *url) {
        if (![NSWorkspace.sharedWorkspace openURL:url]) NSBeep();
    };
    _controller.revealLog = ^(NSURL *logURL) {
        [NSWorkspace.sharedWorkspace activateFileViewerSelectingURLs:@[logURL]];
    };
    _controller.requestQuit = ^(id sender) {
        [NSApp terminate:sender];
    };
    _controller.readyToTerminate = ^{
        // Reply after AppKit has received NSTerminateLater, including if the child
        // exited while the menu was active. Schedule on the run loop rather than
        // the main dispatch queue so a nested termination loop cannot deadlock.
        [NSRunLoop.mainRunLoop performInModes:@[NSRunLoopCommonModes] block:^{
            [NSApp replyToApplicationShouldTerminate:YES];
        }];
    };

    _item.menu = _controller.menu;
    _term = [self quitOnSignal:SIGTERM];
    _interrupt = [self quitOnSignal:SIGINT];

    [_controller refresh];
    [_controller startIfReady];
}

- (dispatch_source_t)quitOnSignal:(int)signum {
    signal(signum, SIG_IGN);
    dispatch_source_t source = dispatch_source_create(DISPATCH_SOURCE_TYPE_SIGNAL, signum, 0, dispatch_get_main_queue());
    dispatch_source_set_event_handler(source, ^{
        [NSRunLoop.mainRunLoop performInModes:@[NSRunLoopCommonModes] block:^{
            [NSApp terminate:nil];
        }];
    });
    dispatch_resume(source);
    return source;
}

- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
    (void)sender;
    if (!_controller) return NSTerminateNow;
    return [_controller beginTermination] ? NSTerminateNow : NSTerminateLater;
}
@end

int ODRunMenuApp(NSString *name, NSString *openTitle, ODConfigFactory makeConfig, ODStatusGlyph glyph) {
    @autoreleasepool {
        umask(0077);
        NSApplication *app = NSApplication.sharedApplication;
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
        __attribute__((objc_precise_lifetime)) ODMenuApp *delegate = [[ODMenuApp alloc] initWithName:name openTitle:openTitle makeConfig:makeConfig glyph:glyph];
        app.delegate = delegate;
        [app run];
    }
    return 0;
}
