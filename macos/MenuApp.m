#import <Cocoa/Cocoa.h>
#import "Launcher.h"
#include <signal.h>
#include <sys/stat.h>

@interface ODMenuApp : NSObject <NSApplicationDelegate>
@end

@implementation ODMenuApp {
    ODLauncher *_launcher;
    NSStatusItem *_item;
    NSMenuItem *_status, *_start, *_stop, *_open, *_log;
    dispatch_source_t _term, _interrupt;
    BOOL _quitting;
}

- (NSMenuItem *)add:(NSString *)title action:(SEL)action to:(NSMenu *)menu {
    NSMenuItem *item = [menu addItemWithTitle:title action:action keyEquivalent:@""];
    item.target = self;
    return item;
}

- (void)applicationDidFinishLaunching:(NSNotification *)note {
    (void)note;
    NSBundle *bundle = NSBundle.mainBundle;
    NSString *name = [bundle objectForInfoDictionaryKey:@"CFBundleName"] ?: @"OKDisk";
    NSString *error = nil;
    NSArray *args = NSProcessInfo.processInfo.arguments;
    ODConfig *config = [ODConfig configForBundle:bundle arguments:[args subarrayWithRange:NSMakeRange(1, args.count - 1)] error:&error];
    _item = [NSStatusBar.systemStatusBar statusItemWithLength:NSVariableStatusItemLength];
    _item.button.title = name;
    NSMenu *menu = [[NSMenu alloc] initWithTitle:name];
    menu.autoenablesItems = NO;
    _status = [self add:@"Stopped" action:NULL to:menu];
    _status.enabled = NO;
    [menu addItem:NSMenuItem.separatorItem];
    _start = [self add:@"Start" action:@selector(start:) to:menu];
    _stop = [self add:@"Stop" action:@selector(stop:) to:menu];
    BOOL server = [[bundle objectForInfoDictionaryKey:@"OKDiskRole"] isEqualToString:@"Server"];
    _open = [self add:server ? @"Open Admin UI" : @"Open Client UI" action:@selector(openUI:) to:menu];
    _log = [self add:@"Show Service Log" action:@selector(showLog:) to:menu];
    [menu addItem:NSMenuItem.separatorItem];
    [self add:[@"Quit " stringByAppendingString:name] action:@selector(quit:) to:menu];
    _item.menu = menu;
    if (config) {
        _launcher = [[ODLauncher alloc] initWithRoot:config.root port:config.port command:config.command startGrace:20 stopGrace:40];
        __weak ODMenuApp *weakSelf = self;
        _launcher.changed = ^{ [weakSelf refresh]; };
        [self refresh];
    } else {
        _start.enabled = _stop.enabled = _open.enabled = _log.enabled = NO;
        _item.button.toolTip = _status.title = error;
        NSLog(@"%@: %@", name, error);
    }
    _term = [self quitOnSignal:SIGTERM];
    _interrupt = [self quitOnSignal:SIGINT];
}

- (dispatch_source_t)quitOnSignal:(int)signum {
    signal(signum, SIG_IGN);
    dispatch_source_t source = dispatch_source_create(DISPATCH_SOURCE_TYPE_SIGNAL, signum, 0, dispatch_get_main_queue());
    dispatch_source_set_event_handler(source, ^{ [NSApp terminate:nil]; });
    dispatch_resume(source);
    return source;
}

- (void)refresh {
    ODPhase phase = _launcher.phase;
    _status.title = _launcher.detail;
    _item.button.toolTip = _launcher.detail;
    _start.enabled = !_quitting && (phase == ODStopped || phase == ODFailed);
    _stop.enabled = !_quitting && (phase == ODReady || phase == ODStarting);
    _open.enabled = !_quitting && phase == ODReady;
    _log.enabled = [NSFileManager.defaultManager fileExistsAtPath:_launcher.logURL.path];
    if (_quitting && _launcher.pid == 0) {
        // Reply after AppKit has received NSTerminateLater, including if the child
        // exited while the menu was active.
        dispatch_async(dispatch_get_main_queue(), ^{ [NSApp replyToApplicationShouldTerminate:YES]; });
    }
}

- (void)start:(id)sender { if (!_quitting) [_launcher start]; }
- (void)stop:(id)sender { [_launcher stop]; }
- (void)openUI:(id)sender {
    NSURL *url = _quitting ? nil : [_launcher browserURL];
    if (url && ![NSWorkspace.sharedWorkspace openURL:url]) NSBeep();
}
- (void)showLog:(id)sender {
    [NSWorkspace.sharedWorkspace activateFileViewerSelectingURLs:@[_launcher.logURL]];
}
- (void)quit:(id)sender { [NSApp terminate:sender]; }
- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
    if (!_launcher.pid) return NSTerminateNow;
    _quitting = YES;
    [_launcher stop];
    [self refresh];
    return NSTerminateLater;
}
@end

int main(void) {
    @autoreleasepool {
        umask(0077);
        NSApplication *app = NSApplication.sharedApplication;
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
        __attribute__((objc_precise_lifetime)) ODMenuApp *delegate = [[ODMenuApp alloc] init];
        app.delegate = delegate;
        [app run];
    }
    return 0;
}
