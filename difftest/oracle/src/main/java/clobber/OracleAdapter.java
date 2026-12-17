package clobber;

import com.google.gson.Gson;
import com.google.gson.JsonObject;
import exchange.core2.core.ExchangeApi;
import exchange.core2.core.ExchangeCore;
import exchange.core2.core.IEventsHandler;
import exchange.core2.core.SimpleEventsProcessor;
import exchange.core2.core.common.CoreSymbolSpecification;
import exchange.core2.core.common.L2MarketData;
import exchange.core2.core.common.OrderAction;
import exchange.core2.core.common.OrderType;
import exchange.core2.core.common.SymbolType;
import exchange.core2.core.common.api.ApiAddUser;
import exchange.core2.core.common.api.ApiAdjustUserBalance;
import exchange.core2.core.common.api.ApiCancelOrder;
import exchange.core2.core.common.api.ApiPlaceOrder;
import exchange.core2.core.common.api.binary.BatchAddSymbolsCommand;
import exchange.core2.core.common.api.reports.SingleUserReportQuery;
import exchange.core2.core.common.api.reports.SingleUserReportResult;
import exchange.core2.core.common.cmd.CommandResultCode;
import exchange.core2.core.common.config.ExchangeConfiguration;

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.Future;

/**
 * The differential oracle. It reads one JSON command per line on stdin, drives exchange-core with
 * it, and answers with one JSON object per line on stdout.
 *
 * <p>It stays deliberately dumb. Every decision about what to compare, and every judgement about
 * whether a difference is our bug or a difference in models, lives on the Go side and in
 * difftest/QUIRKS.md. This process only reports what exchange-core did.
 *
 * <p>The subset being compared is the pair market one: a currency exchange pair, one lot per base
 * unit, one price step per quote minor unit, zero fees, and limit orders that are good till
 * cancelled or immediate or cancel. Fees are zeroed because the two fee models differ (per lot
 * here, basis points there) and a differential test of matching should not be measuring that.
 */
public final class OracleAdapter {

    private static final int SYMBOL = 241;
    private static final int BASE_CURRENCY = 11;
    private static final int QUOTE_CURRENCY = 15;

    private final Gson gson = new Gson();
    private final List<JsonObject> trades = new ArrayList<>();
    private ExchangeCore core;
    private ExchangeApi api;
    private long transactionId = 1;

    public static void main(String[] args) throws Exception {
        new OracleAdapter().run();
    }

    private void run() throws Exception {
        // stdout is the protocol; anything exchange-core wants to say goes to stderr.
        final PrintStream out = new PrintStream(System.out, true, StandardCharsets.UTF_8);
        final BufferedReader in = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));

        String line;
        while ((line = in.readLine()) != null) {
            if (line.isBlank()) {
                continue;
            }
            JsonObject cmd = gson.fromJson(line, JsonObject.class);
            JsonObject reply = new JsonObject();
            try {
                dispatch(cmd, reply);
            } catch (Exception e) {
                reply.addProperty("error", e.toString());
            }
            out.println(gson.toJson(reply));
            if ("shutdown".equals(cmd.get("op").getAsString())) {
                break;
            }
        }
        if (core != null) {
            core.shutdown();
        }
    }

    // Written in the old switch form on purpose: exchange-core needs a Java 11 runtime, and arrow
    // switches did not arrive until 14.
    private void dispatch(JsonObject cmd, JsonObject reply) throws Exception {
        switch (cmd.get("op").getAsString()) {
            case "init":
                init(reply);
                break;
            case "user":
                user(cmd, reply);
                break;
            case "deposit":
                deposit(cmd, reply);
                break;
            case "place":
                place(cmd, reply);
                break;
            case "cancel":
                cancel(cmd, reply);
                break;
            case "book":
                book(cmd, reply);
                break;
            case "balances":
                balances(cmd, reply);
                break;
            case "trades":
                takeTrades(reply);
                break;
            case "shutdown":
                reply.addProperty("ok", true);
                break;
            default:
                reply.addProperty("error", "unknown op " + cmd.get("op"));
        }
    }

    private void init(JsonObject reply) throws Exception {
        SimpleEventsProcessor processor = new SimpleEventsProcessor(new IEventsHandler() {
            @Override
            public void tradeEvent(TradeEvent tradeEvent) {
                // One event can carry several trades: a taker sweeping levels. Each one is
                // recorded separately, which is how our own tape reads.
                for (Trade t : tradeEvent.getTrades()) {
                    JsonObject j = new JsonObject();
                    j.addProperty("price", t.getPrice());
                    j.addProperty("size", t.getVolume());
                    j.addProperty("takerSide", tradeEvent.getTakerAction() == OrderAction.BID ? "buy" : "sell");
                    j.addProperty("makerOrderId", t.getMakerOrderId());
                    j.addProperty("takerOrderId", tradeEvent.getTakerOrderId());
                    trades.add(j);
                }
            }

            @Override
            public void reduceEvent(ReduceEvent reduceEvent) {
            }

            @Override
            public void rejectEvent(RejectEvent rejectEvent) {
            }

            @Override
            public void commandResult(ApiCommandResult commandResult) {
            }

            @Override
            public void orderBook(OrderBook orderBook) {
            }
        });

        core = ExchangeCore.builder()
                .resultsConsumer(processor)
                .exchangeConfiguration(ExchangeConfiguration.defaultBuilder().build())
                .build();
        core.startup();
        api = core.getApi();

        // One lot per base unit and one price step per quote minor unit, so the numbers on the
        // wire mean the same thing on both sides and nothing has to be rescaled to compare.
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
        expect(api.submitBinaryDataAsync(new BatchAddSymbolsCommand(spec)), reply);
    }

    private void user(JsonObject cmd, JsonObject reply) throws Exception {
        expect(api.submitCommandAsync(ApiAddUser.builder()
                .uid(cmd.get("uid").getAsLong())
                .build()), reply);
    }

    private void deposit(JsonObject cmd, JsonObject reply) throws Exception {
        expect(api.submitCommandAsync(ApiAdjustUserBalance.builder()
                .uid(cmd.get("uid").getAsLong())
                .currency(cmd.get("base").getAsBoolean() ? BASE_CURRENCY : QUOTE_CURRENCY)
                .amount(cmd.get("amount").getAsLong())
                .transactionId(transactionId++)
                .build()), reply);
    }

    private void place(JsonObject cmd, JsonObject reply) throws Exception {
        boolean bid = "buy".equals(cmd.get("side").getAsString());
        long price = cmd.get("price").getAsLong();
        CommandResultCode code = api.submitCommandAsync(ApiPlaceOrder.builder()
                .uid(cmd.get("uid").getAsLong())
                .orderId(cmd.get("orderId").getAsLong())
                .price(price)
                // The reserve price is what a bid locks up. Setting it to the limit price makes
                // the reservation the same thing our engine holds, so neither side is quietly
                // reserving more than the other.
                .reservePrice(price)
                .size(cmd.get("size").getAsLong())
                .action(bid ? OrderAction.BID : OrderAction.ASK)
                .orderType("ioc".equals(cmd.get("tif").getAsString()) ? OrderType.IOC : OrderType.GTC)
                .symbol(SYMBOL)
                .build()).get();
        reply.addProperty("result", code.name());
    }

    private void cancel(JsonObject cmd, JsonObject reply) throws Exception {
        CommandResultCode code = api.submitCommandAsync(ApiCancelOrder.builder()
                .uid(cmd.get("uid").getAsLong())
                .orderId(cmd.get("orderId").getAsLong())
                .symbol(SYMBOL)
                .build()).get();
        reply.addProperty("result", code.name());
    }

    private void book(JsonObject cmd, JsonObject reply) throws Exception {
        L2MarketData data = api.requestOrderBookAsync(SYMBOL, cmd.get("depth").getAsInt()).get();
        reply.add("bids", levels(data.bidPrices, data.bidVolumes, data.bidSize));
        reply.add("asks", levels(data.askPrices, data.askVolumes, data.askSize));
    }

    private com.google.gson.JsonArray levels(long[] prices, long[] volumes, int size) {
        com.google.gson.JsonArray arr = new com.google.gson.JsonArray();
        for (int i = 0; i < size; i++) {
            JsonObject level = new JsonObject();
            level.addProperty("price", prices[i]);
            level.addProperty("size", volumes[i]);
            arr.add(level);
        }
        return arr;
    }

    private void balances(JsonObject cmd, JsonObject reply) throws Exception {
        SingleUserReportResult report = api.processReport(
                new SingleUserReportQuery(cmd.get("uid").getAsLong()), 0).get();
        reply.addProperty("base", report.getAccounts().get(BASE_CURRENCY));
        reply.addProperty("quote", report.getAccounts().get(QUOTE_CURRENCY));
    }

    private void takeTrades(JsonObject reply) {
        com.google.gson.JsonArray arr = new com.google.gson.JsonArray();
        trades.forEach(arr::add);
        trades.clear();
        reply.add("trades", arr);
    }

    private void expect(Future<CommandResultCode> future, JsonObject reply) throws Exception {
        CommandResultCode code = future.get();
        reply.addProperty("result", code.name());
        if (code != CommandResultCode.SUCCESS) {
            reply.addProperty("error", "command failed: " + code);
        }
    }
}
