#import <Cocoa/Cocoa.h>
#import "AppConfig.h"
#import "Launcher.h"

@interface ODMenuController : NSObject
@property(nonatomic, readonly) NSMenu *menu;
@property(nonatomic, readonly) NSMenuItem *statusItem;
@property(nonatomic, readonly) NSMenuItem *startItem;
@property(nonatomic, readonly) NSMenuItem *stopItem;
@property(nonatomic, readonly) NSMenuItem *openItem;
@property(nonatomic, readonly) NSMenuItem *backendMenuItem;
@property(nonatomic, readonly) NSMenuItem *goBackendItem;
@property(nonatomic, readonly) NSMenuItem *cBackendItem;
@property(nonatomic, readonly) NSMenuItem *logItem;
@property(nonatomic, readonly) NSMenuItem *quitItem;
@property(nonatomic, readonly) ODLauncher *launcher;
@property(nonatomic, readonly) ODBackend activeBackend;
@property(nonatomic, readonly) BOOL switching;
@property(nonatomic, readonly) BOOL confirmingSwitch;
@property(nonatomic, readonly) BOOL quitting;
@property(nonatomic, readonly) NSString *lastError;

@property(nonatomic, copy) void (^onDetailChanged)(NSString *detail);
@property(nonatomic, copy) BOOL (^confirmRestart)(ODBackend fromBackend, ODBackend toBackend);
@property(nonatomic, copy) void (^presentError)(NSString *title, NSString *message);
@property(nonatomic, copy) void (^openURL)(NSURL *url);
@property(nonatomic, copy) void (^revealLog)(NSURL *logURL);
@property(nonatomic, copy) void (^requestQuit)(id sender);
@property(nonatomic, copy) void (^readyToTerminate)(void);

- (instancetype)initWithName:(NSString *)name
                   openTitle:(NSString *)openTitle
                      config:(ODConfig *)config
                 configError:(NSString *)configError
                  startGrace:(NSTimeInterval)startGrace
                   stopGrace:(NSTimeInterval)stopGrace;
- (void)startIfReady;
- (void)refresh;
- (void)startAction:(id)sender;
- (void)stopAction:(id)sender;
- (void)openUIAction:(id)sender;
- (void)showLogAction:(id)sender;
- (void)selectGoBackend:(id)sender;
- (void)selectCBackend:(id)sender;
- (void)selectBackend:(ODBackend)backend;
- (void)quitAction:(id)sender;
// Returns YES if termination can finish immediately, NO if waiting for the owned daemon to exit.
- (BOOL)beginTermination;
@end
