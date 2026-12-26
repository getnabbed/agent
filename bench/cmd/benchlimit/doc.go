// Command benchlimit runs a command, and everything it starts, on a
// slower machine than the one it is on, and bounds the memory of the
// whole group. bench/pimodel.sh uses it to imitate a Raspberry Pi 4 on a
// faster computer. It is a model, not a measurement; see bench/README.md.
//
//	benchlimit -speed 0.33 [-mode threads|freeze] [-cores 4] [-period 20ms] [-memory 4GiB] [-report FILE] -- command [args...]
//
// A CPU quota on the command as a whole would not do: it bounds the sum
// over all threads, so a program with one busy thread would run at full
// speed under a quota of several slow cores' worth, where on a slower
// machine it would be slower too. There are two ways to slow each thread:
//
//   - threads (the default) gives every thread a quota of its own, -speed
//     of a processor, and all of them together -cores times that. A new
//     thread shares the quota of the thread that started it for a few
//     milliseconds, until it is found. Nothing the program can observe
//     changes but its speed. Threads that take turns under one lock, as
//     Python's do, can together use more than one thread's quota, which a
//     slow processor would not allow, and a thread that runs out of quota
//     holding the lock stalls the others: for such programs the mode is
//     rough in both directions.
//   - freeze stops every thread for the same part of each period. That
//     is the truer picture of a slower processor: all threads slow alike
//     and clocks stay true. But the kernel wakes a frozen thread out of
//     a blocking call, and a socket read with a timeout then fails with
//     EINTR. Programs that do not retry, NZBGet among them, lose their
//     connections.
//
// In both modes the command's group is given the largest scheduling
// weight, so that other work on the machine takes as little as possible
// from the share it is allowed.
//
// It needs Linux and control groups it may write to, which usually means
// root: for threads the version 1 cpu and freezer hierarchies, for freeze
// the version 1 freezer or a version 2 hierarchy, and for -memory the
// memory controller of either.
package main
