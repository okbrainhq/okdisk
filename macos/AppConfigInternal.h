#import "AppConfig.h"

@interface ODConfig ()
@property(nonatomic, readwrite, copy) NSArray<NSString *> *command;
@property(nonatomic, readwrite) ODBackendMask availableBackends;
@property(nonatomic, readwrite) ODBackend defaultBackend;
- (void)setCommand:(NSArray<NSString *> *)command forBackend:(ODBackend)backend;
+ (instancetype)parseArguments:(NSArray<NSString *> *)argv defaultPort:(uint16_t)port
               applicationName:(NSString *)name python:(NSString * __strong *)python error:(NSString **)error;
@end

NSURL *ODHelpersURL(NSBundle *bundle);
