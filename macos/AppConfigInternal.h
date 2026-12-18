#import "AppConfig.h"

@interface ODConfig ()
@property(nonatomic, readwrite, copy) NSArray<NSString *> *command;
+ (instancetype)parseArguments:(NSArray<NSString *> *)argv defaultPort:(uint16_t)port
               applicationName:(NSString *)name python:(NSString * __strong *)python error:(NSString **)error;
@end

NSURL *ODHelpersURL(NSBundle *bundle);
