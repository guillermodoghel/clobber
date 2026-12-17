package clobber;

import exchange.core2.collections.objpool.ObjectsPool;
import exchange.core2.core.ExchangeApi;
import exchange.core2.core.ExchangeCore;
import exchange.core2.core.common.CoreSymbolSpecification;
import exchange.core2.core.common.L2MarketData;
import exchange.core2.core.common.MatcherEventType;
import exchange.core2.core.common.MatcherTradeEvent;
import exchange.core2.core.common.OrderAction;
import exchange.core2.core.common.OrderType;
import exchange.core2.core.common.SymbolType;
import exchange.core2.core.common.api.ApiAddUser;
import exchange.core2.core.common.api.ApiAdjustUserBalance;
import exchange.core2.core.common.api.ApiCancelOrder;
import exchange.core2.core.common.api.ApiCommand;
import exchange.core2.core.common.api.ApiPlaceOrder;
import exchange.core2.core.common.api.binary.BatchAddSymbolsCommand;
import exchange.core2.core.common.cmd.CommandResultCode;
import exchange.core2.core.common.cmd.OrderCommand;
import exchange.core2.core.common.cmd.OrderCommandType;
import exchange.core2.core.common.config.ExchangeConfiguration;
import exchange.core2.core.common.config.LoggingConfiguration;
import exchange.core2.core.common.config.PerformanceConfiguration;
import exchange.core2.core.orderbook.IOrderBook;
import exchange.core2.core.orderbook.OrderBookDirectImpl;
import exchange.core2.core.orderbook.OrderBookEventsHelper;
import exchange.core2.core.orderbook.OrderBookNaiveImpl;

import java.io.BufferedReader;
import java.io.FileReader;
import java.io.PrintWriter;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.TimeUnit;
import java.util.function.ObjLongConsumer;

/**
 * exchange-core driven in process, on the same order flow as Clobber.
 *
 * <p>This is deliberately NOT the JSON adapter next door. The adapter exists so the correctness
 * harness can compare two engines command by command, and a subprocess pipe is a perfectly good
 * way to do that. It is a terrible way to measure anything: a benchmark run through it would be a
 * benchmark of the pipe. So this class drives exchange-core through its own API, in the same JVM,
 * with the workload files read from disk before any clock starts.
 *
 * <p>What is and is not comparable is the whole difficulty. exchange-core is an LMAX Disruptor
 * pipeline: several threads, a grouping stage that batches, a risk engine, a matching engine, and a
 * results stage. Clobber is one thread applying commands synchronously. Throughput through a
 * batching pipeline and throughput through a synchronous call are not the same quantity, and
 * latency through a pipeline includes queueing that a synchronous call does not have. This class
 * therefore measures four things, and the report says which is which:
 *
 * <ul>
 *   <li>pipeline throughput: publish everything as fast as the ring buffer accepts it, and stop the
 *       clock when the results stage has seen the last command. This is exchange-core at its best
 *       and it is the number its own benchmarks report.
 *   <li>synchronous latency: publish one command, spin until the results stage has processed it,
 *       then publish the next. This is the shape of a Clobber call, and it is what a caller sees
 *       who cannot pipeline.
 *   <li>open loop latency at a fixed offered rate: the clock starts when the command was due, not
 *       when the engine got round to it. This is the only latency number that can be compared
 *       between a pipelined engine and a synchronous one without arguing about coordinated
 *       omission.
 *   <li>book only: the matching book driven directly, single threaded, no disruptor and no risk
 *       engine. This is the closest structural analogue of a Clobber Apply call, and it is biased
 *       in exchange-core's favour, because Clobber's Apply also does the ledger work that this
 *       skips.
 * </ul>
 *
 * <p>Warmup: every measured section is preceded by unmeasured repetitions on a fresh core, and
 * every repetition prints its own number so that the reader can see where the JIT settled.
 */
public final class OracleBench {

    private static final int SYMBOL = 241;
    private static final int BASE_CURRENCY = 11;
    private static final int QUOTE_CURRENCY = 15;

    // ---------------------------------------------------------------- results stage state
    //
    // Written by the results thread, read by the main thread. processed is volatile and written
    // last, so a main thread that has seen processed reach N has also seen everything the results
    // thread wrote before it.

    /** How many commands the closed loop latency pass runs. See marketSection. */
    private static int syncLimit = Integer.MAX_VALUE;

    private static volatile long processed = 0;
    private static long trades = 0;
    private static long tradedQty = 0;
    private static boolean countTrades = false;
    private static boolean recordLatency = false;
    private static long[] latencies = new long[0];
    private static int latencyIdx = 0;

    private static final ObjLongConsumer<OrderCommand> CONSUMER = (cmd, seq) -> {
        if (countTrades) {
            MatcherTradeEvent e = cmd.matcherEvent;
            while (e != null) {
                if (e.eventType == MatcherEventType.TRADE) {
                    trades++;
                    tradedQty += e.size;
                }
                e = e.nextEvent;
            }
        }
        if (recordLatency && latencyIdx < latencies.length) {
            latencies[latencyIdx++] = System.nanoTime() - cmd.timestamp;
        }
        processed++;
    };

    public static void main(String[] args) throws Exception {
        String dir = null, only = "", config = "latency", bookOut = null;
        int reps = 10, warmup = 5, rate = 100_000;
        for (int i = 0; i < args.length - 1; i++) {
            switch (args[i]) {
                case "-dir": dir = args[++i]; break;
                case "-only": only = args[++i]; break;
                case "-config": config = args[++i]; break;
                case "-book-out": bookOut = args[++i]; break;
                case "-reps": reps = Integer.parseInt(args[++i]); break;
                case "-warmup": warmup = Integer.parseInt(args[++i]); break;
                case "-rate": rate = Integer.parseInt(args[++i]); break;
                case "-synclimit": syncLimit = Integer.parseInt(args[++i]); break;
                default: break;
            }
        }
        if (dir == null) {
            System.err.println("usage: OracleBench -dir <workload dir> [-config base|latency|throughput] "
                    + "[-only sections] [-reps n] [-warmup n] [-rate n] [-book-out file]");
            System.exit(2);
        }

        System.out.printf("engine=exchange-core-0.5.3 java=%s vm=%s os=%s arch=%s cpus=%d maxHeap=%dMiB%n",
                System.getProperty("java.version"), System.getProperty("java.vm.name"),
                System.getProperty("os.name"), System.getProperty("os.arch"),
                Runtime.getRuntime().availableProcessors(),
                Runtime.getRuntime().maxMemory() / (1 << 20));
        System.out.printf("config=%s %s%n", config, perfConfig(config));
        System.out.printf("threads=%s%n", threadNote(config));

        if (want(only, "market")) marketSection(dir, "market.flow", config, reps, warmup, rate, bookOut);
        if (want(only, "legacy")) marketSection(dir, "legacy.flow", config, reps, warmup, rate, null);
        if (want(only, "aware")) marketSection(dir, "market_aware.flow", config, reps, warmup, rate, bookOut);
        if (want(only, "depth")) depthSection(dir, config, reps, warmup);
        if (want(only, "bookonly")) bookOnlySection(dir, reps, warmup);
        if (want(only, "bookdepth")) bookDepthSection(dir, reps, warmup);
        if (want(only, "mem")) memSection(dir, config);
        if (want(only, "journal")) journalSection(dir, config, reps, warmup, rate);
        if (want(only, "cpu")) cpuSection(dir, config, reps, warmup);
        if (want(only, "tput")) tputSection(dir, config, reps, warmup);
        // Disruptor threads are not daemons, and a core that refused to shut down would keep the
        // JVM alive after the report is written.
        System.out.flush();
        Runtime.getRuntime().halt(0);
    }

    /**
     * Throughput on its own, with as many repetitions as it takes to see the JIT settle. Every
     * repetition is printed: a mean over a series that is still climbing is not a measurement, and
     * the only way for a reader to tell the difference is to see the series.
     */
    private static void tputSection(String dir, String config, int reps, int warmup) throws Exception {
        for (String file : new String[]{"market.flow", "market_aware.flow", "legacy.flow"}) {
            Workload w = read(dir + "/" + file);
            ApiCommand[] setup = toApi(w.setup);
            ApiCommand[] measured = toApi(w.measured);
            System.out.printf("%n[tput %s] %d commands, %d warmup then %d measured repetitions%n",
                    file.replace(".flow", ""), measured.length, warmup, reps);
            double[] rates = new double[reps];
            StringBuilder series = new StringBuilder();
            for (int i = 0; i < warmup + reps; i++) {
                ExchangeCore core = boot(config);
                ExchangeApi api = core.getApi();
                fund(api, w);
                drain(api, setup);
                long target = processed + measured.length;
                long t0 = System.nanoTime();
                for (ApiCommand c : measured) api.submitCommand(c);
                await(target);
                double secs = (System.nanoTime() - t0) / 1e9;
                series.append(String.format("%,.0f ", measured.length / secs));
                if (i >= warmup) rates[i - warmup] = measured.length / secs;
                core.shutdown(200, TimeUnit.MILLISECONDS);
            }
            System.out.printf("  series: %s%n", series.toString().trim());
            System.out.printf("  measured: mean %,.0f commands/s  sd %,.0f (%.1f%%)  min %,.0f  max %,.0f%n",
                    mean(rates), sd(rates), 100 * sd(rates) / mean(rates), min(rates), max(rates));
        }
    }

    /**
     * Throughput per second of process CPU time rather than per second of wall clock. It is the
     * only throughput number that means the same thing for a single threaded engine and for a
     * pipeline that occupies five cores: wall clock throughput rewards using more machine, and this
     * does not. With a busy spin wait strategy the disruptor threads burn CPU whether or not there
     * is work, so this number is unflattering to exchange-core's latency configuration on purpose:
     * it is what the configuration costs.
     */
    private static void cpuSection(String dir, String config, int reps, int warmup) throws Exception {
        System.out.println("\n[cpu] throughput per second of process CPU time");
        for (String file : new String[]{"market.flow", "legacy.flow"}) {
            Workload w = read(dir + "/" + file);
            ApiCommand[] setup = toApi(w.setup);
            ApiCommand[] measured = toApi(w.measured);
            double[] wall = new double[reps], cpu = new double[reps], cores = new double[reps];
            for (int i = 0; i < warmup + reps; i++) {
                ExchangeCore core = boot(config);
                ExchangeApi api = core.getApi();
                fund(api, w);
                drain(api, setup);
                long c0 = processCpuNanos();
                long target = processed + measured.length;
                long t0 = System.nanoTime();
                for (ApiCommand c : measured) api.submitCommand(c);
                await(target);
                double secs = (System.nanoTime() - t0) / 1e9;
                double cpuSecs = (processCpuNanos() - c0) / 1e9;
                if (i >= warmup) {
                    wall[i - warmup] = measured.length / secs;
                    cpu[i - warmup] = measured.length / cpuSecs;
                    cores[i - warmup] = cpuSecs / secs;
                }
                core.shutdown(200, TimeUnit.MILLISECONDS);
            }
            System.out.printf("  %-12s wall %,.0f/s (sd %,.0f)  cpu %,.0f/s (sd %,.0f)  cores busy %.2f%n",
                    file.replace(".flow", ""), mean(wall), sd(wall), mean(cpu), sd(cpu), mean(cores));
        }
    }

    private static long processCpuNanos() {
        java.lang.management.OperatingSystemMXBean bean =
                java.lang.management.ManagementFactory.getOperatingSystemMXBean();
        if (bean instanceof com.sun.management.OperatingSystemMXBean) {
            return ((com.sun.management.OperatingSystemMXBean) bean).getProcessCpuTime();
        }
        return 0;
    }

    private static boolean want(String only, String name) {
        if (only.isEmpty()) return true;
        for (String s : only.split(",")) if (s.equals(name)) return true;
        return false;
    }

    // ---------------------------------------------------------------- configuration

    private static PerformanceConfiguration perfConfig(String name) {
        // The affinity thread factory the shipped latency and throughput builders use needs native
        // thread pinning that is not available on this machine, so it is replaced by a plain thread
        // factory. Everything else is left exactly as exchange-core ships it.
        switch (name) {
            case "base":
                return PerformanceConfiguration.baseBuilder().build();
            case "latency":
                return PerformanceConfiguration.latencyPerformanceBuilder().threadFactory(Thread::new).build();
            case "throughput":
                return PerformanceConfiguration.throughputPerformanceBuilder().threadFactory(Thread::new).build();
            default:
                throw new IllegalArgumentException("unknown config " + name);
        }
    }

    private static String threadNote(String name) {
        PerformanceConfiguration c = perfConfig(name);
        // grouping + risk hold + matching + risk release + results
        int threads = 1 + c.getRiskEnginesNum() + c.getMatchingEnginesNum() + c.getRiskEnginesNum() + 1;
        return threads + " disruptor threads (1 grouping, " + c.getRiskEnginesNum() + " risk hold, "
                + c.getMatchingEnginesNum() + " matching, " + c.getRiskEnginesNum() + " risk release, 1 results)"
                + ", plus the submitting thread. One symbol maps to exactly one matching engine, so extra"
                + " matching engines do not share this workload.";
    }

    // ---------------------------------------------------------------- the workload

    private static final class Cmd {
        char op;
        long id;
        int uid;
        char side;
        long price;
        long qty;
        char tif;
    }

    private static final class Workload {
        String name = "";
        int buyers, sellers;
        long funding, minPrice, maxPrice;
        final List<Cmd> setup = new ArrayList<>();
        final List<Cmd> measured = new ArrayList<>();

        long[] uids() {
            long[] out = new long[buyers + sellers];
            int k = 0;
            for (int i = 0; i < buyers; i++) out[k++] = 1 + i;
            for (int i = 0; i < sellers; i++) out[k++] = 1000 + 1 + i;
            return out;
        }
    }

    private static Workload read(String path) throws Exception {
        Workload w = new Workload();
        boolean measured = false;
        try (BufferedReader r = new BufferedReader(new FileReader(path), 1 << 20)) {
            String line;
            while ((line = r.readLine()) != null) {
                if (line.isEmpty()) continue;
                if (line.charAt(0) == '#') {
                    for (String kv : line.substring(1).trim().split("\\s+")) {
                        int eq = kv.indexOf('=');
                        if (eq < 0) continue;
                        String k = kv.substring(0, eq), v = kv.substring(eq + 1);
                        switch (k) {
                            case "name": w.name = v; break;
                            case "buyers": w.buyers = Integer.parseInt(v); break;
                            case "sellers": w.sellers = Integer.parseInt(v); break;
                            case "funding": w.funding = Long.parseLong(v); break;
                            case "minPrice": w.minPrice = Long.parseLong(v); break;
                            case "maxPrice": w.maxPrice = Long.parseLong(v); break;
                            default: break;
                        }
                    }
                    continue;
                }
                if (line.equals("MEASURE")) {
                    measured = true;
                    continue;
                }
                String[] f = line.split(" ");
                Cmd c = new Cmd();
                if (f[0].equals("P")) {
                    c.op = 'P';
                    c.id = Long.parseLong(f[1]);
                    c.uid = Integer.parseInt(f[2]);
                    c.side = f[3].charAt(0);
                    c.price = Long.parseLong(f[4]);
                    c.qty = Long.parseLong(f[5]);
                    c.tif = f[6].charAt(0);
                } else {
                    c.op = 'C';
                    c.id = Long.parseLong(f[1]);
                    c.uid = Integer.parseInt(f[2]);
                }
                (measured ? w.measured : w.setup).add(c);
            }
        }
        return w;
    }

    /** Turns the workload into exchange-core commands once, outside every measured section. */
    private static ApiCommand[] toApi(List<Cmd> cmds) {
        ApiCommand[] out = new ApiCommand[cmds.size()];
        for (int i = 0; i < out.length; i++) {
            Cmd c = cmds.get(i);
            if (c.op == 'C') {
                out[i] = ApiCancelOrder.builder().uid(c.uid).orderId(c.id).symbol(SYMBOL).build();
            } else {
                out[i] = ApiPlaceOrder.builder()
                        .uid(c.uid)
                        .orderId(c.id)
                        .price(c.price)
                        // The reserve price is what a bid locks up. Setting it to the limit price
                        // makes the reservation the same thing Clobber holds.
                        .reservePrice(c.price)
                        .size(c.qty)
                        .action(c.side == 'B' ? OrderAction.BID : OrderAction.ASK)
                        .orderType(c.tif == 'I' ? OrderType.IOC : OrderType.GTC)
                        .symbol(SYMBOL)
                        .build();
            }
        }
        return out;
    }

    // ---------------------------------------------------------------- the world

    private static ExchangeCore boot(String config) throws Exception {
        processed = 0;
        ExchangeCore core = ExchangeCore.builder()
                .resultsConsumer(CONSUMER)
                .exchangeConfiguration(ExchangeConfiguration.defaultBuilder()
                        .performanceCfg(perfConfig(config))
                        .build())
                .build();
        core.startup();
        CoreSymbolSpecification spec = CoreSymbolSpecification.builder()
                .symbolId(SYMBOL)
                .type(SymbolType.CURRENCY_EXCHANGE_PAIR)
                .baseCurrency(BASE_CURRENCY)
                .quoteCurrency(QUOTE_CURRENCY)
                .baseScaleK(1L)
                .quoteScaleK(1L)
                .takerFee(0L)
                .makerFee(0L)
                .build();
        expect(core.getApi().submitBinaryDataAsync(new BatchAddSymbolsCommand(spec)).get());
        return core;
    }

    private static void fund(ExchangeApi api, Workload w) throws Exception {
        long tx = 1;
        for (long uid : w.uids()) {
            expect(api.submitCommandAsync(ApiAddUser.builder().uid(uid).build()).get());
            expect(api.submitCommandAsync(ApiAdjustUserBalance.builder()
                    .uid(uid).currency(BASE_CURRENCY).amount(w.funding).transactionId(tx++).build()).get());
            expect(api.submitCommandAsync(ApiAdjustUserBalance.builder()
                    .uid(uid).currency(QUOTE_CURRENCY).amount(w.funding).transactionId(tx++).build()).get());
        }
    }

    private static void expect(CommandResultCode code) {
        if (code != CommandResultCode.SUCCESS) throw new IllegalStateException("setup failed: " + code);
    }

    /** Publishes everything and waits for the results stage to catch up. Nothing is timed here. */
    private static void drain(ExchangeApi api, ApiCommand[] cmds) {
        long target = processed + cmds.length;
        for (ApiCommand c : cmds) api.submitCommand(c);
        await(target);
    }

    private static void await(long target) {
        while (processed < target) {
            Thread.onSpinWait();
        }
    }

    // ---------------------------------------------------------------- sections

    private static void marketSection(String dir, String file, String config, int reps, int warmup,
                                      int rate, String bookOut) throws Exception {
        Workload w = read(dir + "/" + file);
        ApiCommand[] setup = toApi(w.setup);
        ApiCommand[] measured = toApi(w.measured);
        System.out.printf("%n[%s] %d measured commands, %d accounts%n",
                file.replace(".flow", ""), measured.length, w.buyers + w.sellers);

        // 1. Pipeline throughput. Publish as fast as the ring buffer accepts, stop when the results
        // stage has seen the last command.
        double[] rates = new double[reps];
        for (int i = 0; i < warmup + reps; i++) {
            ExchangeCore core = boot(config);
            ExchangeApi api = core.getApi();
            fund(api, w);
            drain(api, setup);
            countTrades = false;
            long target = processed + measured.length;
            long t0 = System.nanoTime();
            for (ApiCommand c : measured) api.submitCommand(c);
            await(target);
            double secs = (System.nanoTime() - t0) / 1e9;
            System.out.printf("  rep %2d %s %,.0f commands/s%n", i,
                    i < warmup ? "warmup   " : "measured ", measured.length / secs);
            if (i >= warmup) rates[i - warmup] = measured.length / secs;
            core.shutdown(200, TimeUnit.MILLISECONDS);
        }
        System.out.println("  throughput (pipelined, publish as fast as accepted)");
        System.out.printf("    mean %,.0f commands/s  sd %,.0f  min %,.0f  max %,.0f%n",
                mean(rates), sd(rates), min(rates), max(rates));

        // 2. Synchronous latency: one command in flight at a time.
        //
        // Capped in length, because the grouping stage holds a partial group for up to
        // maxGroupDurationNs and a caller with one command in flight waits the whole window every
        // time. On the throughput configuration that window is 4 milliseconds, so the full flow
        // would take nine hours. The cap is stated in the output.
        int syncN = Math.min(measured.length, syncLimit);
        long[][] syncLat = new long[reps][];
        for (int i = 0; i < warmup + reps; i++) {
            ExchangeCore core = boot(config);
            ExchangeApi api = core.getApi();
            fund(api, w);
            drain(api, setup);
            long[] lat = new long[syncN];
            for (int j = 0; j < syncN; j++) {
                long target = processed + 1;
                long t0 = System.nanoTime();
                api.submitCommand(measured[j]);
                await(target);
                lat[j] = System.nanoTime() - t0;
            }
            if (i >= warmup) syncLat[i - warmup] = lat;
            core.shutdown(200, TimeUnit.MILLISECONDS);
        }
        System.out.printf("  latency, closed loop, one command at a time (first %,d commands)%n", syncN);
        reportLatency("    ", syncLat);

        // 3. Open loop at a fixed offered rate.
        long[][] openLat = new long[reps][];
        long interval = 1_000_000_000L / rate;
        for (int i = 0; i < warmup + reps; i++) {
            ExchangeCore core = boot(config);
            ExchangeApi api = core.getApi();
            fund(api, w);
            drain(api, setup);
            latencies = new long[measured.length];
            latencyIdx = 0;
            recordLatency = true;
            long target = processed + measured.length;
            long start = System.nanoTime();
            for (int j = 0; j < measured.length; j++) {
                long due = start + j * interval;
                while (System.nanoTime() < due) {
                    Thread.onSpinWait();
                }
                // The command carries the moment it was due into the pipeline, and the results
                // stage subtracts it. Nothing is measured from the moment the engine happened to
                // be free, which is what would hide queueing.
                measured[j].timestamp = due;
                api.submitCommand(measured[j]);
            }
            await(target);
            recordLatency = false;
            if (i >= warmup) openLat[i - warmup] = Arrays.copyOf(latencies, latencyIdx);
            core.shutdown(200, TimeUnit.MILLISECONDS);
        }
        System.out.printf("  latency, open loop, offered %,d commands/s%n", rate);
        reportLatency("    ", openLat);

        // 4. The cross check. If the two engines do not end with the same book after the same flow,
        // they did not see the same workload and none of the numbers above mean anything.
        ExchangeCore core = boot(config);
        ExchangeApi api = core.getApi();
        fund(api, w);
        drain(api, setup);
        trades = 0;
        tradedQty = 0;
        countTrades = true;
        drain(api, measured);
        countTrades = false;
        System.out.printf("  workload shape: %,d trades, %,d qty traded%n", trades, tradedQty);
        if (bookOut != null) {
            L2MarketData data = api.requestOrderBookAsync(SYMBOL, 1000).get();
            try (PrintWriter out = new PrintWriter(bookOut)) {
                out.printf("trades %d qty %d%n", trades, tradedQty);
                for (int i = 0; i < data.bidSize; i++) out.printf("B %d %d%n", data.bidPrices[i], data.bidVolumes[i]);
                for (int i = 0; i < data.askSize; i++) out.printf("A %d %d%n", data.askPrices[i], data.askVolumes[i]);
            }
            System.out.printf("  final book written to %s (%d bid levels, %d ask levels)%n",
                    bookOut, data.bidSize, data.askSize);
        }
        core.shutdown(200, TimeUnit.MILLISECONDS);
    }

    private static void depthSection(String dir, String config, int reps, int warmup) throws Exception {
        System.out.println("\n[depth] cost of placing one order against a book of N resting orders");
        for (int depth : new int[]{10, 100, 1_000, 10_000, 100_000}) {
            Workload w = read(dir + "/depth_" + depth + ".flow");
            ApiCommand[] setup = toApi(w.setup);
            ApiCommand[] measured = toApi(w.measured);
            double[] rates = new double[reps];
            long[][] lat = new long[reps][];
            for (int i = 0; i < warmup + reps; i++) {
                ExchangeCore core = boot(config);
                ExchangeApi api = core.getApi();
                fund(api, w);
                drain(api, setup);
                long[] l = new long[measured.length];
                long t0 = System.nanoTime();
                for (int j = 0; j < measured.length; j++) {
                    long target = processed + 1;
                    long at = System.nanoTime();
                    api.submitCommand(measured[j]);
                    await(target);
                    l[j] = System.nanoTime() - at;
                }
                double secs = (System.nanoTime() - t0) / 1e9;
                if (i >= warmup) {
                    rates[i - warmup] = measured.length / secs;
                    lat[i - warmup] = l;
                }
                core.shutdown(200, TimeUnit.MILLISECONDS);
            }
            System.out.printf("  %,9d resting  throughput %,.0f/s (sd %,.0f)  ", depth, mean(rates), sd(rates));
            reportLatency("", lat);
        }
    }

    /**
     * The matching book on its own: one thread, a direct call, no disruptor and no risk engine.
     * This is the closest structural analogue of a Clobber Apply, and it is biased in
     * exchange-core's favour: Clobber's Apply also moves money, and this does not.
     */
    private static void bookOnlySection(String dir, int reps, int warmup) throws Exception {
        for (String impl : new String[]{"direct", "naive"}) {
            System.out.printf("%n[bookonly %s] the matching book called directly, single threaded%n", impl);
            for (String file : new String[]{"market.flow", "legacy.flow"}) {
                Workload w = read(dir + "/" + file);
                OrderCommand[] setup = toOrderCommands(w.setup);
                OrderCommand[] measured = toOrderCommands(w.measured);
                double[] rates = new double[reps];
                long[][] lat = new long[reps][];
                for (int i = 0; i < warmup + reps; i++) {
                    IOrderBook book = newBook(impl);
                    for (OrderCommand c : setup) run(book, c);
                    long t0 = System.nanoTime();
                    for (OrderCommand c : measured) run(book, c);
                    double secs = (System.nanoTime() - t0) / 1e9;
                    // Latency in a separate pass, so the throughput number carries no clock reads.
                    IOrderBook book2 = newBook(impl);
                    for (OrderCommand c : setup) run(book2, c);
                    long[] l = new long[measured.length];
                    for (int j = 0; j < measured.length; j++) {
                        long at = System.nanoTime();
                        run(book2, measured[j]);
                        l[j] = System.nanoTime() - at;
                    }
                    if (i >= warmup) {
                        rates[i - warmup] = measured.length / secs;
                        lat[i - warmup] = l;
                    }
                }
                System.out.printf("  %-12s throughput %,.0f commands/s (sd %,.0f)  ",
                        file.replace(".flow", ""), mean(rates), sd(rates));
                reportLatency("", lat);
            }
        }
    }

    /**
     * The same book depth question asked of the book alone. Through the disruptor the answer is
     * dominated by the round trip, which says nothing about how the book scales; called directly it
     * measures what it claims to.
     */
    private static void bookDepthSection(String dir, int reps, int warmup) throws Exception {
        for (String impl : new String[]{"direct", "naive"}) {
            System.out.printf("%n[bookdepth %s] placing one order against a book of N resting orders, book called directly%n", impl);
            for (int depth : new int[]{10, 100, 1_000, 10_000, 100_000}) {
                Workload w = read(dir + "/depth_" + depth + ".flow");
                OrderCommand[] setup = toOrderCommands(w.setup);
                OrderCommand[] measured = toOrderCommands(w.measured);
                double[] rates = new double[reps];
                long[][] lat = new long[reps][];
                for (int i = 0; i < warmup + reps; i++) {
                    IOrderBook book = newBook(impl);
                    for (OrderCommand c : setup) run(book, c);
                    long t0 = System.nanoTime();
                    for (OrderCommand c : measured) run(book, c);
                    double secs = (System.nanoTime() - t0) / 1e9;
                    IOrderBook book2 = newBook(impl);
                    for (OrderCommand c : setup) run(book2, c);
                    long[] l = new long[measured.length];
                    for (int j = 0; j < measured.length; j++) {
                        long at = System.nanoTime();
                        run(book2, measured[j]);
                        l[j] = System.nanoTime() - at;
                    }
                    if (i >= warmup) {
                        rates[i - warmup] = measured.length / secs;
                        lat[i - warmup] = l;
                    }
                }
                System.out.printf("  %,9d resting  throughput %,.0f/s (sd %,.0f)  ", depth, mean(rates), sd(rates));
                reportLatency("", lat);
            }
        }
    }

    private static IOrderBook newBook(String impl) {
        CoreSymbolSpecification spec = CoreSymbolSpecification.builder()
                .symbolId(SYMBOL).type(SymbolType.CURRENCY_EXCHANGE_PAIR)
                .baseCurrency(BASE_CURRENCY).quoteCurrency(QUOTE_CURRENCY)
                .baseScaleK(1L).quoteScaleK(1L).takerFee(0L).makerFee(0L).build();
        ObjectsPool pool = ObjectsPool.createDefaultTestPool();
        if (impl.equals("direct")) {
            return new OrderBookDirectImpl(spec, pool,
                    OrderBookEventsHelper.NON_POOLED_EVENTS_HELPER, LoggingConfiguration.DEFAULT);
        }
        return new OrderBookNaiveImpl(spec, pool,
                OrderBookEventsHelper.NON_POOLED_EVENTS_HELPER, LoggingConfiguration.DEFAULT);
    }

    private static OrderCommand[] toOrderCommands(List<Cmd> cmds) {
        OrderCommand[] out = new OrderCommand[cmds.size()];
        for (int i = 0; i < out.length; i++) {
            Cmd c = cmds.get(i);
            OrderCommand o = new OrderCommand();
            o.orderId = c.id;
            o.uid = c.uid;
            o.symbol = SYMBOL;
            if (c.op == 'C') {
                o.command = OrderCommandType.CANCEL_ORDER;
            } else {
                o.command = OrderCommandType.PLACE_ORDER;
                o.price = c.price;
                o.reserveBidPrice = c.price;
                o.size = c.qty;
                o.action = c.side == 'B' ? OrderAction.BID : OrderAction.ASK;
                o.orderType = c.tif == 'I' ? OrderType.IOC : OrderType.GTC;
            }
            out[i] = o;
        }
        return out;
    }

    private static void run(IOrderBook book, OrderCommand c) {
        c.matcherEvent = null;
        c.resultCode = CommandResultCode.VALID_FOR_MATCHING_ENGINE;
        if (c.command == OrderCommandType.PLACE_ORDER) {
            book.newOrder(c);
        } else {
            book.cancelOrder(c);
        }
        // Walk the events, the way the results stage would, so the two harnesses both pay for
        // consuming what the engine produced.
        MatcherTradeEvent e = c.matcherEvent;
        long n = 0;
        while (e != null) {
            n += e.size;
            e = e.nextEvent;
        }
        if (n == Long.MIN_VALUE) System.out.print("");
        c.matcherEvent = null;
    }

    private static void memSection(String dir, String config) throws Exception {
        System.out.println("\n[memory] heap per resting order, measured as a slope between two book sizes");
        long[] counts = new long[2];
        double[] bytes = new double[2];
        int k = 0;
        for (String file : new String[]{"mem_100000.flow", "mem_1000000.flow"}) {
            Workload w = read(dir + "/" + file);
            ApiCommand[] setup = toApi(w.setup);
            ExchangeCore core = boot(config);
            ExchangeApi api = core.getApi();
            fund(api, w);
            long before = usedHeap();
            drain(api, setup);
            long after = usedHeap();
            counts[k] = setup.length;
            bytes[k] = after - before;
            System.out.printf("  %,9d resting  heap +%.1f MiB  %.0f bytes per resting order%n",
                    setup.length, (after - before) / (double) (1 << 20), (after - before) / (double) setup.length);
            k++;
            core.shutdown(200, TimeUnit.MILLISECONDS);
        }
        if (counts[1] > counts[0]) {
            System.out.printf("  slope between the two points: %.0f bytes per resting order%n",
                    (bytes[1] - bytes[0]) / (counts[1] - counts[0]));
        }
    }

    /**
     * Durability, which is where the two products are genuinely comparable rather than only
     * structurally similar. exchange-core's journal runs as a disruptor stage in parallel with the
     * matching engine, and the results stage waits for both, so a command that has reached the
     * results stage is on disk. The journal file is opened in "rwd" mode, which is write through,
     * and the buffer is flushed at every batch boundary. That is the same promise Clobber's journal
     * makes: nothing is acknowledged before it is durable.
     *
     * <p>Recovery is measured the same way: a second core is started against the journal the first
     * one wrote, and startup replays it.
     */
    private static void journalSection(String dir, String config, int reps, int warmup, int rate) throws Exception {
        Workload w = read(dir + "/market.flow");
        ApiCommand[] measured = toApi(w.measured);
        System.out.printf("%n[journal] %d commands, journalling on, results stage waits for the journal%n",
                measured.length);

        double[] rates = new double[reps];
        long[][] lat = new long[reps][];
        double[] replayRates = new double[reps];
        long[] bytes = new long[reps];
        for (int i = 0; i < warmup + reps; i++) {
            java.nio.file.Path folder = java.nio.file.Files.createTempDirectory("ecjournal");
            String exchangeId = "BENCH";
            ExchangeCore core = bootJournalling(config, folder.toString(), exchangeId, false);
            ExchangeApi api = core.getApi();
            fund(api, w);

            long target = processed + measured.length;
            long t0 = System.nanoTime();
            for (ApiCommand c : measured) api.submitCommand(c);
            await(target);
            double secs = (System.nanoTime() - t0) / 1e9;

            shutdownQuietly(core);

            // Latency of a durable acknowledgement, offered at a fixed rate, on a fresh core and a
            // fresh journal so that it sees exactly the same commands the throughput pass did.
            java.nio.file.Path folder2 = java.nio.file.Files.createTempDirectory("ecjournal");
            ExchangeCore core2 = bootJournalling(config, folder2.toString(), exchangeId, false);
            ExchangeApi api2 = core2.getApi();
            fund(api2, w);
            latencies = new long[measured.length];
            latencyIdx = 0;
            recordLatency = true;
            long interval = 1_000_000_000L / rate;
            long target2 = processed + measured.length;
            long start = System.nanoTime();
            for (int j = 0; j < measured.length; j++) {
                long due = start + j * interval;
                while (System.nanoTime() < due) Thread.onSpinWait();
                measured[j].timestamp = due;
                api2.submitCommand(measured[j]);
            }
            await(target2);
            recordLatency = false;
            long[] l = Arrays.copyOf(latencies, latencyIdx);
            shutdownQuietly(core2);
            deleteTree(folder2);

            long size = 0;
            try (java.util.stream.Stream<java.nio.file.Path> files = java.nio.file.Files.list(folder)) {
                for (java.nio.file.Path p : files.toArray(java.nio.file.Path[]::new)) {
                    size += java.nio.file.Files.size(p);
                }
            }

            // Recovery: a fresh core replays the journal during startup.
            processed = 0;
            long r0 = System.nanoTime();
            ExchangeCore restored = bootJournalling(config, folder.toString(), exchangeId, true);
            double replaySecs = (System.nanoTime() - r0) / 1e9;
            long replayed = processed;
            shutdownQuietly(restored);

            System.out.printf("  rep %2d %s %,.0f commands/s journalled, %,d journal bytes, "
                            + "replayed %,d commands in %.3fs (%,.0f/s)%n",
                    i, i < warmup ? "warmup  " : "measured", measured.length / secs, size,
                    replayed, replaySecs, replayed / replaySecs);
            if (i >= warmup) {
                rates[i - warmup] = measured.length / secs;
                lat[i - warmup] = l;
                replayRates[i - warmup] = replayed / replaySecs;
                bytes[i - warmup] = size;
            }
            deleteTree(folder);
        }
        System.out.printf("  throughput with the journal on: mean %,.0f commands/s (sd %,.0f)%n",
                mean(rates), sd(rates));
        System.out.printf("  durable acknowledgement latency, open loop, offered %,d commands/s%n", rate);
        reportLatency("    ", lat);
        System.out.printf("  replay: mean %,.0f commands/s (sd %,.0f)%n", mean(replayRates), sd(replayRates));
        System.out.printf("  journal size: %,d bytes for %,d commands%n", bytes[0], measured.length);
    }

    /**
     * With journalling on, the disruptor does not always drain within a bounded wait on this
     * machine. That is worth reporting rather than hiding, and it must not stop the rest of the
     * run, so a shutdown that does not complete is printed and stepped over.
     */
    private static void shutdownQuietly(ExchangeCore core) {
        try {
            core.shutdown(10, TimeUnit.SECONDS);
        } catch (RuntimeException e) {
            System.out.printf("  (shutdown did not complete in 10s: %s)%n", e.getMessage());
        }
    }

    private static ExchangeCore bootJournalling(String config, String folder, String exchangeId,
                                                boolean replay) throws Exception {
        exchange.core2.core.processors.journaling.DiskSerializationProcessorConfiguration diskCfg =
                exchange.core2.core.processors.journaling.DiskSerializationProcessorConfiguration.builder()
                        .storageFolder(folder)
                        .snapshotLz4CompressorFactory(
                                exchange.core2.core.processors.journaling.DiskSerializationProcessorConfiguration.LZ4_FAST)
                        .journalFileMaxSize(4000L * 1024 * 1024)
                        .journalBufferSize(256 * 1024)
                        .journalBatchCompressThreshold(2048)
                        .journalLz4CompressorFactory(
                                exchange.core2.core.processors.journaling.DiskSerializationProcessorConfiguration.LZ4_FAST)
                        .build();
        exchange.core2.core.common.config.InitialStateConfiguration init = replay
                ? exchange.core2.core.common.config.InitialStateConfiguration
                        .lastKnownStateFromJournal(exchangeId, 0, 0)
                : exchange.core2.core.common.config.InitialStateConfiguration
                        .cleanStartJournaling(exchangeId);
        ExchangeConfiguration cfg = ExchangeConfiguration.defaultBuilder()
                .performanceCfg(perfConfig(config))
                .initStateCfg(init)
                .serializationCfg(exchange.core2.core.common.config.SerializationConfiguration.builder()
                        .enableJournaling(true)
                        .serializationProcessorFactory(c ->
                                new exchange.core2.core.processors.journaling.DiskSerializationProcessor(c, diskCfg))
                        .build())
                .build();
        processed = replay ? processed : 0;
        ExchangeCore core = ExchangeCore.builder().resultsConsumer(CONSUMER).exchangeConfiguration(cfg).build();
        core.startup();
        if (!replay) {
            CoreSymbolSpecification spec = CoreSymbolSpecification.builder()
                    .symbolId(SYMBOL).type(SymbolType.CURRENCY_EXCHANGE_PAIR)
                    .baseCurrency(BASE_CURRENCY).quoteCurrency(QUOTE_CURRENCY)
                    .baseScaleK(1L).quoteScaleK(1L).takerFee(0L).makerFee(0L).build();
            expect(core.getApi().submitBinaryDataAsync(new BatchAddSymbolsCommand(spec)).get());
        }
        return core;
    }

    private static void deleteTree(java.nio.file.Path p) throws Exception {
        try (java.util.stream.Stream<java.nio.file.Path> s = java.nio.file.Files.walk(p)) {
            java.nio.file.Path[] all = s.toArray(java.nio.file.Path[]::new);
            for (int i = all.length - 1; i >= 0; i--) java.nio.file.Files.deleteIfExists(all[i]);
        }
    }

    private static long usedHeap() throws Exception {
        // Three collections and a pause, which is the most a Java heap measurement can honestly
        // claim. The slope between two book sizes is the number to trust; the absolute figures
        // carry the core's fixed preallocation.
        for (int i = 0; i < 3; i++) {
            System.gc();
            Thread.sleep(200);
        }
        Runtime rt = Runtime.getRuntime();
        return rt.totalMemory() - rt.freeMemory();
    }

    // ---------------------------------------------------------------- statistics

    private static void reportLatency(String indent, long[][] reps) {
        double[] p50 = new double[reps.length], p99 = new double[reps.length], p999 = new double[reps.length];
        for (int i = 0; i < reps.length; i++) {
            long[] l = reps[i].clone();
            Arrays.sort(l);
            p50[i] = at(l, 0.50);
            p99[i] = at(l, 0.99);
            p999[i] = at(l, 0.999);
        }
        System.out.printf("%sp50 %s  p99 %s  p999 %s%n", indent, dur(p50), dur(p99), dur(p999));
    }

    private static double at(long[] sorted, double q) {
        int i = (int) (sorted.length * q);
        if (i >= sorted.length) i = sorted.length - 1;
        return sorted[i];
    }

    private static String dur(double[] xs) {
        return String.format("%s (sd %s)", ns(mean(xs)), ns(sd(xs)));
    }

    private static String ns(double v) {
        if (v < 1_000) return String.format("%.0fns", v);
        if (v < 1_000_000) return String.format("%.3fus", v / 1_000);
        return String.format("%.3fms", v / 1_000_000);
    }

    private static double mean(double[] xs) {
        double s = 0;
        for (double x : xs) s += x;
        return xs.length == 0 ? 0 : s / xs.length;
    }

    private static double sd(double[] xs) {
        double m = mean(xs), s = 0;
        for (double x : xs) s += (x - m) * (x - m);
        return xs.length == 0 ? 0 : Math.sqrt(s / xs.length);
    }

    private static double min(double[] xs) {
        double m = Double.MAX_VALUE;
        for (double x : xs) m = Math.min(m, x);
        return m;
    }

    private static double max(double[] xs) {
        double m = -Double.MAX_VALUE;
        for (double x : xs) m = Math.max(m, x);
        return m;
    }
}
