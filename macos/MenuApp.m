#import <Cocoa/Cocoa.h>
#import "Launcher.h"
#import "MenuApp.h"
#include <signal.h>
#include <sys/stat.h>

@interface ODMenuApp : NSObject <NSApplicationDelegate>
- (instancetype)initWithName:(NSString *)name openTitle:(NSString *)openTitle makeConfig:(ODConfigFactory)makeConfig glyph:(ODStatusGlyph)glyph;
@end

@implementation ODMenuApp {
    NSString *_name, *_openTitle;
    ODConfigFactory _makeConfig;
    ODStatusGlyph _glyph;
    ODLauncher *_launcher;
    NSStatusItem *_item;
    NSMenuItem *_status, *_start, *_stop, *_open, *_log;
    dispatch_source_t _term, _interrupt;
    BOOL _quitting;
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

- (NSMenuItem *)add:(NSString *)title action:(SEL)action to:(NSMenu *)menu {
    NSMenuItem *item = [menu addItemWithTitle:title action:action keyEquivalent:@""];
    item.target = self;
    return item;
}

- (void)applicationDidFinishLaunching:(NSNotification *)note {
    (void)note;
    NSBundle *bundle = NSBundle.mainBundle;
    NSString *error = nil;
    NSArray *args = NSProcessInfo.processInfo.arguments;
    ODConfig *config = _makeConfig(bundle, [args subarrayWithRange:NSMakeRange(1, args.count - 1)], &error);
    _item = [NSStatusBar.systemStatusBar statusItemWithLength:NSSquareStatusItemLength];
    ODConfigureStatusButton(_item.button, _name, _glyph);
    NSMenu *menu = [[NSMenu alloc] initWithTitle:_name];
    menu.autoenablesItems = NO;
    _status = [self add:@"Stopped" action:NULL to:menu];
    _status.enabled = NO;
    [menu addItem:NSMenuItem.separatorItem];
    _start = [self add:@"Start" action:@selector(start:) to:menu];
    _stop = [self add:@"Stop" action:@selector(stop:) to:menu];
    _open = [self add:_openTitle action:@selector(openUI:) to:menu];
    _log = [self add:@"Show Service Log" action:@selector(showLog:) to:menu];
    [menu addItem:NSMenuItem.separatorItem];
    [self add:[@"Quit " stringByAppendingString:_name] action:@selector(quit:) to:menu];
    _item.menu = menu;
    _term = [self quitOnSignal:SIGTERM];
    _interrupt = [self quitOnSignal:SIGINT];
    if (config) {
        _launcher = [[ODLauncher alloc] initWithRoot:config.root port:config.port command:config.command startGrace:20 stopGrace:40];
        __weak ODMenuApp *weakSelf = self;
        _launcher.changed = ^{ [weakSelf refresh]; };
        [self refresh];
        [_launcher start];
    } else {
        _start.enabled = _stop.enabled = _open.enabled = _log.enabled = NO;
        _status.title = error;
        ODSetStatusButtonDetail(_item.button, _name, error);
        NSLog(@"%@: %@", _name, error);
    }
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

- (void)refresh {
    ODPhase phase = _launcher.phase;
    _status.title = _launcher.detail;
    ODSetStatusButtonDetail(_item.button, _name, _launcher.detail);
    _start.enabled = !_quitting && (phase == ODStopped || phase == ODFailed);
    _stop.enabled = !_quitting && (phase == ODReady || phase == ODStarting);
    _open.enabled = !_quitting && phase == ODReady;
    _log.enabled = [NSFileManager.defaultManager fileExistsAtPath:_launcher.logURL.path];
    if (_quitting && _launcher.pid == 0) {
        // Reply after AppKit has received NSTerminateLater, including if the child
        // exited while the menu was active. Schedule on the run loop rather than
        // the main dispatch queue so a nested termination loop cannot deadlock.
        [NSRunLoop.mainRunLoop performInModes:@[NSRunLoopCommonModes] block:^{
            [NSApp replyToApplicationShouldTerminate:YES];
        }];
    }
}

- (void)start:(id)sender { (void)sender; if (!_quitting) [_launcher start]; }
- (void)stop:(id)sender { (void)sender; [_launcher stop]; }
- (void)openUI:(id)sender {
    (void)sender;
    NSURL *url = _quitting ? nil : [_launcher browserURL];
    if (url && ![NSWorkspace.sharedWorkspace openURL:url]) NSBeep();
}
- (void)showLog:(id)sender {
    (void)sender;
    [NSWorkspace.sharedWorkspace activateFileViewerSelectingURLs:@[_launcher.logURL]];
}
- (void)quit:(id)sender { [NSApp terminate:sender]; }
- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
    (void)sender;
    if (!_launcher.pid) return NSTerminateNow;
    _quitting = YES;
    [_launcher stop];
    [self refresh];
    return NSTerminateLater;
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
