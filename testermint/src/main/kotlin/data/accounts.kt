package com.productscience.data

import com.google.gson.annotations.SerializedName
import java.math.BigInteger

data class AccountWrapper(
    val account: Account
)

data class Account(
    @SerializedName("@type")
    val type: String,
    val value: AccountValue
)

data class AccountValue(
    val address: String,
    val publicKey: String?,
    // uint64; from cosmos-sdk v0.55 new account numbers have the top bit set (x/auth GenerateID),
    // so they do not fit in a signed Long.
    val accountNumber: BigInteger,
    val sequence: Long,
    val name: String?,
    val permissions: List<String>?,
    val baseVestingAccount: BaseVestingAccount?,
)

data class BaseVestingAccount(
    val originalVesting: List<VestingCoin>?,
    val delegatedFree: List<VestingCoin>?,
    val delegatedVesting: List<VestingCoin>?,
    val endTime: String?
)

// Coin for vesting accounts (amount is string in JSON)
data class VestingCoin(
    val denom: String,
    val amount: String
)

