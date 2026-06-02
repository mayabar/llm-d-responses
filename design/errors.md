POST with previous_response_id which is not in the DB
{
  "error": {
    "message": "No response found with id '2222'. It may have been deleted.",
    "type": "invalid_request_error",
    "param": "previous_response_id",
    "code": "invalid_response_id"
  }
}

* Add retries to upsteram client


