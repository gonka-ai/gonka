import com.google.gson.JsonParser
import com.productscience.*
import com.productscience.data.Balance
import com.productscience.data.UpdateParams
import com.productscience.data.DevshardSettlementData
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test

abstract class WorkCoinsTestBase : DevshardVersiondTestBase() {
    private data class Supply(val amount: Balance)

    protected data class Snapshot(val height: Long, val supply: Long, val burned: Long, val fees: Long)

    protected fun LocalInferencePair.snapshot(): Snapshot {
        val height = getCurrentBlockHeight()
        val at = listOf("--height", height.toString())
        val supply = node.execAndParse<Supply>(listOf("query", "bank", "total-supply-of", "ngonka") + at)
        val totals = node.execAndParse<ApplicationCLI.TokenomicsWrapper>(
            listOf("query", "inference", "show-tokenomics-data") + at
        )
        return Snapshot(height, supply.amount.amount, totals.tokenomicsData.totalBurned, totals.tokenomicsData.totalFees)
    }

    protected fun LocalInferencePair.assertBurn(before: Snapshot, expected: Long) {
        val after = snapshot()
        assertThat(after.burned - before.burned).isEqualTo(expected)
        // Bank coinbase events include both per-block inflation and epoch rewards.
        val minted = (before.height + 1..after.height).sumOf { height ->
            val url = "http://localhost:26657/block_results?height=$height"
            val json = node.exec(listOf("wget", "-qO-", url)).joinToString("")
            val block = JsonParser.parseString(json).asJsonObject["result"].asJsonObject
            block["finalize_block_events"].asJsonArray
                .filter { it.asJsonObject["type"].asString == "coinbase" }
                .sumOf { event ->
                    val amount = event.asJsonObject["attributes"].asJsonArray
                        .single { it.asJsonObject["key"].asString == "amount" }
                    amount.asJsonObject["value"].asString.removeSuffix("ngonka").toLong()
                }
        }
        assertThat(before.supply + minted - after.supply).isEqualTo(expected)
    }

    protected fun DevshardSettlementData.payments(slots: List<String>): Map<String, Long> =
        hostStats.mapIndexed { i, stat ->
            val fee = fees / slots.size + if (i < fees % slots.size) 1 else 0
            slots[stat.slotId] to stat.cost + fee
        }.groupBy({ it.first }, { it.second }).mapValues { it.value.sum() }
}

class WorkCoinsBurnTests : WorkCoinsTestBase() {
    private fun LocalInferencePair.settleNextEpoch(
        handle: LocalInferencePair.DevshardProxyHandle,
        user: DevshardTestUser,
        escrow: com.productscience.data.DevshardEscrow,
        rateBps: Int,
    ): DevshardSettlementData {
        waitForDevshardPreFinalize()
        val result = finalizeDevshardProxy(handle.proxyUrl)
        if (getEpochData().latestEpoch.index == escrow.epochIndex.toLong()) waitForNextEpoch()
        assertThat(getEpochData().latestEpoch.index).isEqualTo(escrow.epochIndex.toLong() + 1)
        val tx = settleDevshardEscrow(result.rawJson, from = user.keyName)
        assertThat(tx.code).withFailMessage(tx.rawLog).isZero()
        val gross = result.parsed.payments(escrow.slots)
        val payments = tx.events.filter { it.type == "transfer" }.map { event ->
            event.attributes.associate { it.key to it.value }
        }
        for ((recipient, amount) in gross) {
            val net = amount - amount * rateBps / 10_000
            if (net > 0) assertThat(payments.any {
                it["recipient"] == recipient && it["amount"] == "${net}ngonka"
            }).isTrue()
        }
        assertThat(getBalance(user.address)).isEqualTo(user.fundAmount - gross.values.sum())
        return result.parsed
    }

    @Test
    fun `governance changes the burn for settlement and pruning`() {
        val (cluster, genesis) = initCluster(config = overrideConfig, reboot = true)
        genesis.waitForNextEpoch()
        waitForOverrideVersionedHealth(genesis)
        cluster.stubDevshardChatResponse()

        fun setRate(rate: Int) {
            val params = genesis.getParams()
            val updated = params.copy(tokenomicsParams = params.tokenomicsParams.copy(workCoinsBurnRateBps = rate))
            genesis.runProposal(cluster, UpdateParams(params = updated))
            assertThat(genesis.getParams().tokenomicsParams.workCoinsBurnRateBps).isEqualTo(rate)
        }

        val amount = 7_000_000_000L
        assertThat(genesis.getParams().tokenomicsParams.workCoinsBurnRateBps).isZero()
        fun checkSettlement(rate: Int, nextEpoch: Boolean) {
            if (rate != 0) setRate(rate)
            val user = genesis.createFundedDevshardUser("burn-$rate")
            if (nextEpoch) genesis.waitForNextInferenceWindow() else genesis.waitForStage(EpochStage.CLAIM_REWARDS, 3)
            val id = genesis.createDevshardEscrowForUser(amount, user.keyName, modelId = devshardEscrowModel)
            val escrow = genesis.node.queryDevshardEscrow(id).escrow!!
            val handle = genesis.startDevshardProxy(
                escrowId = id, keyName = user.keyName, routePrefix = overrideRoutePrefix, isolatedStorage = true
            )
            try {
                genesis.waitForDevshardProxyWarmup(handle.proxyUrl)
                assertThat(genesis.sendChatCompletion(handle.proxyUrl, defaultModel, "burn test")).isNotEmpty()
                val before = genesis.snapshot()
                val result = if (!nextEpoch) {
                    genesis.assertDevshardSettlement(handle, id, user, amount).parsed
                } else {
                    genesis.settleNextEpoch(handle, user, escrow, rate)
                }
                val gross = result.payments(escrow.slots)
                val expected = gross.values.sumOf { it * rate / 10_000 }
                if (rate > 0) assertThat(expected).isPositive()
                genesis.assertBurn(before, expected)
                if (!nextEpoch) {
                    assertThat(genesis.getEpochData().latestEpoch.index).isEqualTo(escrow.epochIndex.toLong())
                    val prior = genesis.node.getRawParticipants(before.height).participant.associateBy { it.index }
                    val current = genesis.node.getRawParticipants().participant.associateBy { it.index }
                    for ((host, payment) in gross) {
                        val credit = current.getValue(host).coinBalance - prior.getValue(host).coinBalance
                        assertThat(credit).isEqualTo(payment - payment * rate / 10_000)
                    }
                    val net = gross.values.sum() - expected
                    genesis.waitForStage(EpochStage.CLAIM_REWARDS)
                    genesis.waitForBlock(10) {
                        it.node.getTokenomics().tokenomicsData.totalFees - before.fees == net
                    }
                }
            } finally {
                genesis.stopDevshardProxy(id)
            }
        }

        checkSettlement(0, nextEpoch = false)
        checkSettlement(1000, nextEpoch = true)
        checkSettlement(2000, nextEpoch = false)

        setRate(10_000)
        val user = genesis.createFundedDevshardUser("burn-prune")
        genesis.waitForNextInferenceWindow()
        val id = genesis.createDevshardEscrowForUser(amount, user.keyName, modelId = devshardEscrowModel)
        val before = genesis.snapshot()
        repeat(2) { genesis.waitForNextEpoch() }
        genesis.node.waitForNextBlock(2)
        assertThat(genesis.node.queryDevshardEscrow(id).found).isFalse()
        genesis.assertBurn(before, amount)
        assertThat(genesis.getBalance(user.address)).isEqualTo(user.fundAmount - amount)
    }
}

class AdditionalWorkCoinsTests : WorkCoinsTestBase() {
    @Test
    fun `additional work coins burn at account settlement`() {
        val version = prepareReleaseStyleDevsharddArtifact().approvedVersion
        val config = versiondConfig(
            genesisSpec = mergedGenesisSpec(devshardNoRestrictionsSpec, approvedVersionsSpec(listOf(version))),
            env = overrideVersiondEnv,
        )
        val (cluster, genesis) = initCluster(config = config, reboot = true)
        genesis.waitForNextEpoch()
        waitForOverrideVersionedHealth(genesis)
        cluster.stubDevshardChatResponse()
        val params = genesis.getParams()
        val updated = params.copy(tokenomicsParams = params.tokenomicsParams.copy(workCoinsBurnRateBps = 1000))
        genesis.runProposal(cluster, UpdateParams(params = updated))
        val user = genesis.createFundedDevshardUser("additional-work")
        genesis.waitForNextInferenceWindow(windowSizeInBlocks = 10)
        val amount = 7_000_000_000L
        val id = genesis.createDevshardEscrowForUser(amount, user.keyName, modelId = devshardEscrowModel)
        val escrow = genesis.node.queryDevshardEscrow(id).escrow!!
        val pool = 1_000_000L
        val tx = genesis.submitTransaction(
            listOf("inference", "fund-additional-work-coins", devshardEscrowModel, version.name,
                escrow.epochIndex.toString(), pool.toString())
        )
        assertThat(tx.code).isZero()
        val handle = genesis.startDevshardProxy(
            escrowId = id, keyName = user.keyName, routePrefix = overrideRoutePrefix, isolatedStorage = true
        )
        try {
            genesis.waitForDevshardProxyWarmup(handle.proxyUrl)
            assertThat(genesis.sendChatCompletion(handle.proxyUrl, defaultModel, "additional work")).isNotEmpty()
            val before = genesis.snapshot()
            val result = genesis.assertDevshardSettlement(handle, id, user, amount).parsed
            val ordinaryBurn = result.payments(escrow.slots).values.sumOf { it / 10 }
            val costs = result.hostStats.groupBy { escrow.slots[it.slotId] }.values.map { stats -> stats.sumOf { it.cost } }
            val total = costs.sum()
            assertThat(total).isPositive()
            val extraBurn = costs.sumOf { pool * it / total / 10 }
            genesis.waitForNextEpoch()
            genesis.assertBurn(before, ordinaryBurn + extraBurn)
        } finally {
            genesis.stopDevshardProxy(id)
        }
    }
}
