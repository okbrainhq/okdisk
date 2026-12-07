#import <Foundation/Foundation.h>

typedef NS_ENUM(NSInteger, ODPhase) { ODStopped, ODStarting, ODReady, ODStopping, ODFailed };

@interface ODLauncher : NSObject
@property(nonatomic, readonly) ODPhase phase;
@property(nonatomic, readonly) pid_t pid;
@property(nonatomic, readonly) NSString *detail;
@property(nonatomic, readonly) NSURL *logURL;
@property(nonatomic, copy) void (^changed)(void);
- (instancetype)initWithRoot:(NSURL *)root port:(uint16_t)port command:(NSArray<NSString *> *)command
                 startGrace:(NSTimeInterval)startGrace stopGrace:(NSTimeInterval)stopGrace;
- (void)start;
- (void)stop;
// Refreshes ownership before returning a URL; nil unless it's safe to offer the UI.
- (NSURL *)browserURL;
@end

@interface ODConfig : NSObject
@property(nonatomic, readonly) BOOL server;
@property(nonatomic, readonly) uint16_t port;
@property(nonatomic, readonly) NSURL *root;
@property(nonatomic, readonly) NSArray<NSString *> *command;
// argv excludes argv[0]. Resources are resolved exclusively from this bundle.
+ (instancetype)configForBundle:(NSBundle *)bundle arguments:(NSArray<NSString *> *)argv error:(NSString **)error;
@end
