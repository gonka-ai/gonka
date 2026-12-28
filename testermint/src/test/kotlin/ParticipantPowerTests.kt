import com.productscience.ApplicationCLI
import com.productscience.EpochStage
import com.productscience.data.StakeValidator
import com.productscience.data.StakeValidatorStatus
import com.productscience.initCluster
import com.productscience.logSection
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test

class ParticipantPowerTests : TestermintTest() {
    @Test
    fun `power to zero removes participant from validators`() {
        val (cluster, genesis) = initCluster()
        genesis.markNeedsReboot()
        val zeroParticipant = cluster.joinPairs.first()
        logSection("Setting ${zeroParticipant.name} to 0 power")
        val zeroParticipantKey = zeroParticipant.node.getValidatorInfo()
        genesis.waitForStage(EpochStage.SET_NEW_VALIDATORS)

        zeroParticipant.setPocWeight(0)
        zeroParticipant.waitForNextEpoch()
        zeroParticipant.node.waitForNextBlock(1)
        logSection("Confirming ${zeroParticipant.name} is removed from validators")
        val validatorsAfter = genesis.node.getValidators()
        // cosmos-sdk v0.55.0-ps1 deletes a zero-power validator from x/staking
        // (DeleteZeroPowerValidators) instead of keeping it UNBONDING with zero tokens.
        assertThat(validatorsAfter.validators).noneMatch {
            it.consensusPubkey.value == zeroParticipantKey.key
        }
        val cometValidators = genesis.node.getCometValidators()
        assertThat(cometValidators.validators).noneMatch {
            it.pubKey.key == zeroParticipantKey.key
        }
        assertThat(cometValidators.validators).hasSize(2)
    }

    @Test
    fun `power to zero and back again restores validator`() {
        val (cluster, genesis) = initCluster()
        val zeroParticipant = cluster.joinPairs.first()
        logSection("Setting ${zeroParticipant.name} to 0 power")
        val zeroParticipantKey = zeroParticipant.node.getValidatorInfo()
        val participants = genesis.api.getParticipants()
        genesis.waitForStage(EpochStage.SET_NEW_VALIDATORS)
        genesis.markNeedsReboot()
        // Looks like comet validators will only be changed with a 2 block more
        // setNewValidators -- EndBlock: change module state: active participants, epoch groups
        // setNewValidators + 1 -- EndBlock: epoch group change is detected and a call to staking is made
        // setNewValidators + 2 -- staking module update validator update is visible
        // setNewValidators + 3 -- the staking update is propagated to comet

        zeroParticipant.setPocWeight(0)
        zeroParticipant.waitForNextEpoch()
        zeroParticipant.node.waitForNextBlock(1)
        logSection("Confirming ${zeroParticipant.name} is removed from validators")
        val validatorsAfter = genesis.node.getValidators()
        // cosmos-sdk v0.55.0-ps1 deletes a zero-power validator from x/staking
        // (DeleteZeroPowerValidators) instead of keeping it UNBONDING with zero tokens.
        assertThat(validatorsAfter.validators).noneMatch {
            it.consensusPubkey.value == zeroParticipantKey.key
        }
        // Ideally just add here smth like "wait for 1 block?"
        val cometValidators = genesis.node.getCometValidators()
        assertThat(cometValidators.validators).noneMatch {
            it.pubKey.key == zeroParticipantKey.key
        }
        assertThat(cometValidators.validators).hasSize(2)

        logSection("Setting ${zeroParticipant.name} back to 15 power")
        zeroParticipant.setPocWeight(10)
        // A returning participant has CapWeight 0 for the first epoch (its previous
        // confirmed weight was 0) and only reaches the proven weight the following
        // epoch, so wait two epochs before it is restored to the validator set.
        zeroParticipant.waitForNextEpoch()
        zeroParticipant.waitForNextEpoch()
        zeroParticipant.node.waitForNextBlock(1)

        logSection("Confirming ${zeroParticipant.name} is back in validators")
        val validatorsAfterRejoin = genesis.node.getValidators()
        val rejoinedValidator = validatorsAfterRejoin.validators.first {
            it.consensusPubkey.value == zeroParticipantKey.key
        }

        assertThat(rejoinedValidator.tokens).isEqualTo(10)
        assertThat(rejoinedValidator.status).contains("BONDED")
        val cometValidatorsAfterRejoin = genesis.node.getCometValidators()
        assertThat(cometValidatorsAfterRejoin.validators).anyMatch {
            it.pubKey.key == zeroParticipantKey.key
        }
        assertThat(cometValidatorsAfterRejoin.validators).hasSize(3)
    }

    @Test
    fun `change a participants power`() {
        val (_, genesis) = initCluster(reboot = true)
        logSection("Changing ${genesis.name} power to 11")
        genesis.setPocWeight(11)
        // CapWeight (the trust weight backing validator power) is capped at the
        // previous epoch's confirmed weight, so a weight *increase* only counts
        // one epoch after it is proven. Wait two epochs for 11 to settle.
        genesis.waitForNextEpoch()
        genesis.waitForNextEpoch()
        genesis.node.waitForNextBlock(1)

        logSection("Verifying change")
        val tokensAfterChange = genesis.node.getStakeValidator().tokens

        logSection("Changing ${genesis.name} power back to 10")
        genesis.setPocWeight(10)
        // Lowering weight is immediate (the cap only ever lowers), so one epoch suffices.
        genesis.waitForNextEpoch()
        genesis.node.waitForNextBlock(1)

        logSection("Verifying change back")
        val updatedGenesisTokens = genesis.node.getStakeValidator().tokens

        assertThat(updatedGenesisTokens).isEqualTo(10)
        assertThat(tokensAfterChange).isEqualTo(11)
    }
}

fun ApplicationCLI.getStakeValidator(): StakeValidator {
    val validators = getValidators()
    val valKey = getValidatorInfo().key
    val validator = validators.validators.first { it.consensusPubkey.value == valKey }
    return validator
}
