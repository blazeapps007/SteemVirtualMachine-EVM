// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

/// @title Turns stakes into weights that sum to exactly 10000.
/// Same algorithm as svm.bank's (oracle/go/multisig/apportion.go): largest remainder, minimum weight 1,
/// ties by address ascending. There is no 40-member limit, which is a Steem rule.
library Apportion {
    error NoStake();

    /// @dev Sorts both arrays in place by signer and returns the weights in that order. Stakes must be
    /// non-zero and signers unique.
    function weights(address[] memory signers, uint256[] memory stakes) internal pure returns (uint16[] memory out) {
        uint256 n = signers.length;
        if (n == 0) revert NoStake();
        for (uint256 i = 1; i < n; ++i) {
            address a = signers[i];
            uint256 t = stakes[i];
            uint256 j = i;
            while (j > 0 && signers[j - 1] > a) {
                signers[j] = signers[j - 1];
                stakes[j] = stakes[j - 1];
                --j;
            }
            signers[j] = a;
            stakes[j] = t;
        }

        uint256 total;
        for (uint256 i; i < n; ++i) {
            total += stakes[i];
        }
        if (total == 0) revert NoStake();

        out = new uint16[](n);
        uint256[] memory rem = new uint256[](n);
        uint256 left = 10_000;
        for (uint256 i; i < n; ++i) {
            uint256 num = stakes[i] * 10_000;
            out[i] = uint16(num / total);
            rem[i] = num % total + 1; // +1 so a used remainder (0) is never picked again
            left -= out[i];
        }
        for (; left > 0; --left) {
            uint256 best;
            for (uint256 i = 1; i < n; ++i) {
                if (rem[i] > rem[best]) best = i;
            }
            rem[best] = 0;
            ++out[best];
        }
        for (uint256 i; i < n; ++i) {
            if (out[i] != 0) continue;
            out[i] = 1;
            uint256 donor;
            for (uint256 k = 1; k < n; ++k) {
                if (out[k] > out[donor]) donor = k;
            }
            --out[donor];
        }
    }
}
