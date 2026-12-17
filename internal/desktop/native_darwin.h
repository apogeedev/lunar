#include <stdbool.h>
#include <stdint.h>

// Makes every window ask lunarDecideNavigation before it loads anything. Call it
// before the first window exists. False means that the guard is not in place.
bool lunarInstallNavigationGuard(void);

// Makes the app ignore a Quit that comes while it is already quitting.
void lunarInstallQuitGuard(void);

bool lunarIsMainThread(void);

// Runs the main run loop for up to the given time. Main thread only.
void lunarTurnMainLoop(double seconds);

// Cancels the folder panel attached to an NSWindow, if there is one. Main
// thread only.
void lunarDismissFolderPanel(void *window);

// Shows an error and waits until it is dismissed. Any thread.
void lunarShowError(const char *title, const char *message);

// Asks whether to quit although the given failure to save. Main thread only.
// lunarQuit meanwhile answers yes.
bool lunarAskQuitAnyway(const char *failure);

// Quits as the menu does, without waiting. Any thread, once the app runs.
void lunarQuit(void);

// Keeps App Nap away until the process ends.
void lunarStayAwake(void);

// Calls lunarHost[name]() in the page and reports to lunarPageAnswered, once and
// on the main thread, when its promise is settled. Any thread, once the app runs.
void lunarCallPage(const char *name, uintptr_t handle);
