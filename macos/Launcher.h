#import <Foundation/Foundation.h>

typedef NS_ENUM(NSInteger, ODPhase) { ODStopped, ODStarting, ODReady, ODStopping, ODFailed };

@interface ODLauncher : NSObject
@property(nonatomic, readonly) ODPhase phase;
@property(nonatomic, readonly) pid_t pid;
@property(nonatomic, readonly) NSString *detail;
@property(nonatomic, readonly) NSURL *logURL;
@property(nonatomic, readonly, copy) NSArray<NSString *> *command;
@property(nonatomic, copy) void (^changed)(void);
- (instancetype)initWithRoot:(NSURL *)root port:(uint16_t)port command:(NSArray<NSString *> *)command
                 startGrace:(NSTimeInterval)startGrace stopGrace:(NSTimeInterval)stopGrace;
// Updates the launch command only when no child is active (ODStopped or ODFailed with pid == 0).
- (BOOL)setCommand:(NSArray<NSString *> *)command;
// Resets a stopped failure state back to ODStopped without starting a process.
- (void)resetStoppedState;
- (void)start;
- (void)stop;
// Refreshes ownership before returning a URL; nil unless it's safe to offer the UI.
- (NSURL *)browserURL;
@end
