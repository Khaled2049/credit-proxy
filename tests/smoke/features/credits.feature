Feature: Credit Balance
  Users can query their balance. Credits come only from the INITIAL_CREDITS
  grant; there is no endpoint that adds them.

  # These scenarios assert exact balances from a zero base, so the stack must
  # grant no free credits on first touch. Bring it up with `make docker-up-smoke`
  # (INITIAL_CREDITS=0); the default stack grants INITIAL_CREDITS and will fail
  # the "zero balance" / exact-amount assertions. Balances are seeded straight
  # into Redis, so REDIS_URL must reach the stack's Redis.

  Background:
    Given a unique test user

  Scenario: Balance reflects the user's credits
    Given I have 1000 credits
    When I check my balance
    Then the response status should be 200
    And the available_credits should be 1000

  Scenario: New user starts with zero balance
    When I check my balance
    Then the response status should be 200
    And the available_credits should be 0
